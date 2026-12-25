package keeper

import (
	"context"
	"math/big"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func TestPlannerKeepsCallersApart(t *testing.T) {
	p, r, strategies, _ := scaleFixture(t, 3)
	r.accepted = map[int]bool{1: true, 2: true}
	other := common.Address{5}
	r.members[1].Snapshot.Caller, strategies[1].Caller = other, other
	plan, err := p.PrepareExecution(t.Context(), strategies)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, member := range plan.Members {
		names = append(names, member.Name)
		if member.Plan.Snapshot.Caller != p.Caller {
			t.Fatal("a batch mixes callers")
		}
	}
	if len(plan.Failures) != 0 || !slices.Equal(names, []string{strategies[0].Config.Name, strategies[2].Config.Name}) {
		t.Fatalf("members %v, failures %v", names, plan.Failures)
	}
	// Those of the other caller get their turn once the first ones are done.
	if plan, err = p.PrepareExecution(t.Context(), strategies[1:2]); err != nil || len(plan.Members) != 1 || plan.Members[0].Plan.Snapshot.Caller != other {
		t.Fatalf("members %v: %v", plan.Members, err)
	}
}

func TestPlannerGoesOnAfterOneCallersFailure(t *testing.T) {
	p, r, strategies, _ := scaleFixture(t, 2)
	r.accepted = map[int]bool{1: true}
	other := common.Address{5}
	r.members[1].Snapshot.Caller, strategies[1].Caller = other, other
	r.bad, r.deferredError = r.members[0].Snapshot.Executor, errors.New("broken")
	plan, err := p.PrepareExecution(t.Context(), strategies)
	if err != nil || len(plan.Members) != 1 || plan.Members[0].Name != strategies[1].Config.Name || plan.Failures[strategies[0].Config.Name] == nil {
		t.Fatalf("plan %+v: %v", plan, err)
	}
	r.members[1].Snapshot.Caller = common.Address{}
	plan, err = p.PrepareExecution(t.Context(), strategies[1:])
	if !onlyNotReady(err) || len(plan.Members) != 0 {
		t.Fatalf("one that was switched off isn't idle: %v", err)
	}
	if !OnlyStrategyFailures(err) {
		t.Fatal("one that was switched off counts against the service")
	}
}

func TestPlannerSharesItsTimeBetweenCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, r, strategies, _ := scaleFixture(t, 2)
		r.accepted = map[int]bool{1: true}
		other := common.Address{5}
		r.members[1].Snapshot.Caller, strategies[1].Caller = other, other
		source := p.PermissionSource
		first := true
		p.PermissionSource = permissionSourceFunc(func(ctx context.Context, chain *big.Int, snapshot recipes.Snapshot) ([]byte, error) {
			if first {
				first = false
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return source.PermissionTree(ctx, chain, snapshot)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		plan, err := p.PrepareExecution(ctx, strategies)
		if err != nil || len(plan.Members) != 1 || plan.Members[0].Name != strategies[1].Config.Name {
			t.Fatalf("a slow caller took the time of the others: %v", err)
		}
	})
}

func TestKeeperWaitsLongerForOneThatKeepsFailing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, p, _ := runtimeHarness(t)
		k.Strategies[0].Config.Interval = 0
		addRuntimeStrategy(t, k, p, "two", 0x11, 0x21)
		planned := map[string]int{}
		failure := errors.New("its call reverts")
		k.Planner = planningHook{runtimePlanner: p, prepare: func(_ context.Context, strategies []Strategy) (ExecutionPlan, error) {
			for _, strategy := range strategies {
				planned[strategy.Config.Name]++
			}
			if strategies[0].Config.Name == "one" && failure != nil {
				failures := map[string]error{"one": failure}
				return ExecutionPlan{Failures: failures}, candidateFailures(failures)
			}
			return ExecutionPlan{}, provider.ErrNotReady
		}}
		tick := func(wait time.Duration) {
			time.Sleep(wait)
			if err := k.Tick(t.Context()); !OnlyStrategyFailures(err) {
				t.Fatalf("one automation counts against the service: %v", err)
			}
		}
		for range 5 {
			tick(time.Second)
		}
		if planned["one"] != 5 {
			t.Fatalf("tried %d times", planned["one"])
		}
		tick(time.Second)
		if planned["one"] != 5 || planned["two"] != 6 {
			t.Fatalf("tried %v", planned)
		}
		for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour} {
			tick(wait - 2*time.Second)
			if planned["one"] != 5+i {
				t.Fatalf("tried too early after %s: %d", wait, planned["one"])
			}
			tick(2 * time.Second)
			if planned["one"] != 6+i {
				t.Fatalf("not tried after %s: %d", wait, planned["one"])
			}
		}
		// It works again: the count starts anew.
		failure = nil
		tick(time.Hour)
		failure = errors.New("again")
		before := planned["one"]
		for range 4 {
			tick(time.Second)
		}
		if planned["one"] != before+4 {
			t.Fatalf("still waits after it worked: %d, %d", before, planned["one"])
		}
	})
}

func TestKeeperDoesNotPunishForWhatIsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, shared := range []error{errPermissionSource, context.DeadlineExceeded} {
			k, p, _ := runtimeHarness(t)
			planned := 0
			k.Planner = planningHook{runtimePlanner: p, prepare: func(context.Context, []Strategy) (ExecutionPlan, error) {
				planned++
				failures := map[string]error{"one": errors.Errorf("our backend: %w", shared)}
				return ExecutionPlan{Failures: failures}, candidateFailures(failures)
			}}
			for range 20 {
				_ = k.Tick(t.Context())
			}
			if planned != 20 {
				t.Fatalf("tried %d times", planned)
			}
		}
	})
}

// Another one has work in every tick, so the broken one is tried last, alone.
func TestKeeperCountsFailuresBesideOneThatWorks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, p, _ := runtimeHarness(t)
		k.Strategies[0].Config.Interval = 0
		addRuntimeStrategy(t, k, p, "two", 0x11, 0x21)
		k.Sender = &immediateSender{}
		planned := 0
		prepare := p.PrepareExecution
		k.Planner = planningHook{runtimePlanner: p, prepare: func(ctx context.Context, strategies []Strategy) (ExecutionPlan, error) {
			if strategies[0].Config.Name == "one" {
				return prepare(ctx, strategies[:1])
			}
			planned++
			failures := map[string]error{"two": errors.New("its call reverts")}
			return ExecutionPlan{Failures: failures}, candidateFailures(failures)
		}}
		for range 20 {
			time.Sleep(time.Second)
			_ = k.Tick(t.Context())
		}
		if planned != 5 {
			t.Fatalf("tried %d times", planned)
		}
	})
}

// The network was down: nothing says that one of them is broken.
func TestKeeperDoesNotWaitWhenAllFail(t *testing.T) {
	k, p, _ := runtimeHarness(t)
	addRuntimeStrategy(t, k, p, "two", 0x11, 0x21)
	planned := 0
	k.Planner = planningHook{runtimePlanner: p, prepare: func(_ context.Context, strategies []Strategy) (ExecutionPlan, error) {
		planned += len(strategies)
		failures := map[string]error{}
		for _, strategy := range strategies {
			failures[strategy.Config.Name] = errors.New("no answer")
		}
		return ExecutionPlan{Failures: failures}, candidateFailures(failures)
	}}
	for range 20 {
		_ = k.Tick(t.Context())
	}
	if planned != 40 {
		t.Fatalf("tried %d times", planned)
	}
}

func TestOnlyStrategyFailures(t *testing.T) {
	own := &StrategyError{Name: "one", Err: errors.New("reverts")}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nothing", nil, true},
		{"idle", provider.ErrNotReady, true},
		{"one", own, true},
		{"several", errors.Join(own, errors.Join(own, provider.ErrNotReady)), true},
		{"wrapped", errors.Errorf("tick: %w", own), true},
		{"the network", errors.New("no answer"), false},
		{"the network and one", errors.Join(own, errors.New("no answer")), false},
	} {
		if got := OnlyStrategyFailures(tc.err); got != tc.want {
			t.Fatalf("%s: %v", tc.name, got)
		}
	}
}

func TestKeeperSaysWhatWentThrough(t *testing.T) {
	for _, reverted := range []bool{false, true} {
		k, _, sender := runtimeHarness(t)
		var confirmed []string
		k.Confirmed = func(strategy string, hash common.Hash) { confirmed = append(confirmed, strategy+" "+hash.Hex()) }
		if err := k.Tick(t.Context()); err != nil || len(confirmed) != 0 {
			t.Fatal("said before it was confirmed", confirmed, err)
		}
		sender.result = confirmedResult()
		sender.result.Reverted = reverted
		want := []string{"one " + sender.result.Hash.Hex()}
		if reverted {
			want = nil
		}
		_ = k.Tick(t.Context())
		if !slices.Equal(confirmed, want) {
			t.Fatalf("reverted %v: %v", reverted, confirmed)
		}
	}
}

func TestKeeperTakesNewStrategiesAndFinishesOldWork(t *testing.T) {
	k, p, sender := runtimeHarness(t)
	addRuntimeStrategy(t, k, p, "two", 0x11, 0x21)
	first, second := k.Strategies[0], k.Strategies[1]
	k.SetStrategies([]Strategy{first})
	if err := k.Tick(t.Context()); err != nil || len(sender.requests) != 1 || !slices.Equal(p.visits[0], []string{"one"}) {
		t.Fatalf("visits %v: %v", p.visits, err)
	}
	// It was switched off while its transaction is on the way.
	k.SetStrategies([]Strategy{second})
	if !k.Pending() {
		t.Fatal("forgot a transaction on the way")
	}
	sender.result = confirmedResult()
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if last := p.visits[len(p.visits)-1]; !slices.Equal(last, []string{"two"}) {
		t.Fatalf("planned %v", last)
	}
	k.SetStrategies([]Strategy{second})
	if len(k.Strategies) != 1 || len(k.settlements) != 0 {
		t.Fatalf("kept %d, settlements %d", len(k.Strategies), len(k.settlements))
	}
}
