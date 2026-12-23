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
	"github.com/go-logr/logr"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
	"github.com/symbioticfi/merkle-executor/sdk/transaction"
)

type testProvider struct{}

func (*testProvider) RecipeRequirements(provider.Snapshot, recipes.Recipe, *recipes.Tree) (RecipeRequirements, error) {
	return RecipeRequirements{}, nil
}
func (*testProvider) PrepareRecipe(context.Context, provider.Snapshot, recipes.Recipe, *recipes.Tree, map[uint]*big.Int) ([]provider.Output, error) {
	return []provider.Output{{}}, nil
}

type runtimePlanner struct {
	plans         map[string]Plan
	visits        [][]string
	failures      map[string]error
	err, guardErr error
}

func (p *runtimePlanner) PrepareExecution(_ context.Context, strategies []Strategy) (ExecutionPlan, error) {
	var names []string
	for _, s := range strategies {
		names = append(names, s.Config.Name)
	}
	p.visits = append(p.visits, names)
	if p.err != nil {
		return ExecutionPlan{}, p.err
	}
	for _, s := range strategies {
		if plan, ok := p.plans[s.Config.Name]; ok {
			return ExecutionPlan{To: plan.Snapshot.Executor, Members: []PlanMember{{Name: s.Config.Name, Plan: plan}}, Failures: p.failures}, nil
		}
	}
	return ExecutionPlan{}, provider.ErrNotReady
}
func (*runtimePlanner) ConfirmedSnapshot(_ context.Context, s provider.Snapshot) (provider.Snapshot, error) {
	return s, nil
}
func (p *runtimePlanner) VerifyConfirmedSnapshot(context.Context, provider.Snapshot) error {
	return p.guardErr
}

type runtimeSender struct {
	busy               bool
	requests           []transaction.ExecutionRequest
	result             *transaction.ExecutionResult
	polls              int
	submitErr, pollErr error
}

func (s *runtimeSender) Submit(_ context.Context, r transaction.ExecutionRequest) error {
	s.requests = append(s.requests, r)
	s.busy = true
	return s.submitErr
}
func (s *runtimeSender) Poll(context.Context) (*transaction.ExecutionResult, error) {
	s.polls++
	if s.pollErr != nil {
		return nil, s.pollErr
	}
	if s.result != nil {
		s.busy = false
		r := s.result
		s.result = nil
		return r, nil
	}
	return nil, nil
}

type immediateSender struct {
	runtimeSender
	afterSubmit func()
	afterPoll   func()
}

type runtimeExecutionTicket struct{ runtimeSender }

func (*runtimeExecutionTicket) Signed() bool { return true }

type runtimeGroupSender struct {
	runtimeSender
	group   []transaction.ExecutionRequest
	tickets []*runtimeExecutionTicket
}

func (s *runtimeGroupSender) SubmitGroup(_ context.Context, requests []transaction.ExecutionRequest) ([]transaction.ExecutionTicket, error) {
	s.group = append(s.group, requests...)
	tickets := make([]transaction.ExecutionTicket, len(requests))
	for i := range tickets {
		ticket := &runtimeExecutionTicket{runtimeSender{busy: true}}
		s.tickets = append(s.tickets, ticket)
		tickets[i] = ticket
	}
	return tickets, nil
}

func TestKeeperGroupsIndependentExecutorsAndSettlesEachReceipt(t *testing.T) {
	k, planner, _ := runtimeHarness(t)
	addRuntimeStrategy(t, k, planner, "two", 0x11, 0x21)
	firstAccount := common.HexToAddress(k.Strategies[0].Config.Account)
	addRuntimeStrategy(t, k, planner, "same account", firstAccount[0], 0x22)
	k.Strategies[2].Config.Account = firstAccount.Hex()
	sender := &runtimeGroupSender{}
	k.Sender = sender
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sender.group) != 2 || len(sender.requests) != 0 {
		t.Fatalf("expected two independent envelopes in one submission, got %d grouped and %d single", len(sender.group), len(sender.requests))
	}
	sender.tickets[1].result = confirmedResult()
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !k.Pending() || !sender.tickets[0].Busy() || sender.tickets[1].Busy() || k.next["two"].IsZero() {
		t.Fatal("settling the second envelope disturbed the first")
	}
}

func (s *immediateSender) Submit(ctx context.Context, request transaction.ExecutionRequest) error {
	err := s.runtimeSender.Submit(ctx, request)
	s.result = confirmedResult()
	if s.afterSubmit != nil {
		s.afterSubmit()
	}
	return err
}

func (s *immediateSender) Poll(ctx context.Context) (*transaction.ExecutionResult, error) {
	result, err := s.runtimeSender.Poll(ctx)
	if result != nil && s.afterPoll != nil {
		s.afterPoll()
	}
	return result, err
}

func addRuntimeStrategy(t *testing.T, k *Keeper, planner *runtimePlanner, name string, account, executor byte) {
	t.Helper()
	strategy := k.Strategies[0]
	strategy.Config.Name = name
	strategy.Config.Account = common.Address{account}.Hex()
	strategy.Config.Executor = common.Address{executor}.Hex()
	plan := freezeExecution(ExecutionPlan{Members: []PlanMember{{Plan: planner.plans["one"]}}}).Members[0].Plan
	plan.Snapshot.Account, plan.Recipe.Account = common.Address{account}, common.Address{account}
	plan.Snapshot.Executor, plan.Recipe.Executor = common.Address{executor}, common.Address{executor}
	k.Strategies = append(k.Strategies, strategy)
	planner.plans[name] = plan
}

func TestRAMDrainsImmediatelyConfirmedExecutorsInOneTick(t *testing.T) {
	for _, interval := range []time.Duration{0, time.Hour} {
		t.Run(interval.String(), func(t *testing.T) {
			k, planner, _ := runtimeHarness(t)
			k.Strategies[0].Config.Interval = interval
			addRuntimeStrategy(t, k, planner, "two", 0x11, 0x21)
			addRuntimeStrategy(t, k, planner, "three", 0x12, 0x22)
			sender := &immediateSender{}
			k.Sender = sender
			if err := k.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(sender.requests) != 3 || sender.polls != 3 || k.Pending() {
				t.Fatalf("sends=%d polls=%d pending=%v", len(sender.requests), sender.polls, k.Pending())
			}
			for i, name := range []string{"one", "two", "three"} {
				if len(planner.visits[i]) == 0 || planner.visits[i][0] != name {
					t.Fatalf("priority changed: %v", planner.visits)
				}
			}
		})
	}
}

func TestRAMDrainRechecksIdleExecutorAfterConfirmedEffects(t *testing.T) {
	k, planner, _ := runtimeHarness(t)
	k.Strategies[0].Config.Interval = 0
	addRuntimeStrategy(t, k, planner, "two", 0x11, 0x21)
	first := planner.plans["one"]
	delete(planner.plans, "one")
	sender := &immediateSender{}
	sender.afterPoll = func() { planner.plans["one"] = first }
	k.Sender = sender
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sender.requests) != 2 || sender.polls != 2 || k.Pending() {
		t.Fatalf("sends=%d polls=%d pending=%v", len(sender.requests), sender.polls, k.Pending())
	}
	if sender.requests[0].To != planner.plans["two"].Snapshot.Executor || sender.requests[1].To != first.Snapshot.Executor {
		t.Fatal("idle executor did not run after the other executor confirmed")
	}
	if len(planner.visits) != 2 || len(planner.visits[1]) != 1 || planner.visits[1][0] != "one" {
		t.Fatalf("confirmed executor was retried or idle executor was skipped: %v", planner.visits)
	}
}

func TestRAMDrainStopsOnPendingWithoutRepeatedPolling(t *testing.T) {
	k, planner, sender := runtimeHarness(t)
	addRuntimeStrategy(t, k, planner, "two", 0x11, 0x21)
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sender.requests) != 1 || sender.polls != 1 || len(planner.visits) != 1 || !k.Pending() {
		t.Fatalf("pending work spun: sends=%d polls=%d prepares=%d", len(sender.requests), sender.polls, len(planner.visits))
	}
}

func TestRAMDrainCancellationRetainsSubmission(t *testing.T) {
	k, planner, _ := runtimeHarness(t)
	addRuntimeStrategy(t, k, planner, "two", 0x11, 0x21)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sender := &immediateSender{afterSubmit: cancel}
	k.Sender = sender
	if err := k.Tick(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	if len(sender.requests) != 1 || sender.polls != 0 || !k.Pending() {
		t.Fatal("canceled drain consumed or replaced signed ownership")
	}
}

func TestRAMReportsFailedCandidateWithoutBlockingHealthyWork(t *testing.T) {
	for _, mode := range []string{"send", "simulate"} {
		t.Run(mode, func(t *testing.T) {
			k, planner, _ := runtimeHarness(t)
			k.Mode = mode
			addRuntimeStrategy(t, k, planner, "two", 0x11, 0x21)
			delete(planner.plans, "two")
			failure := errors.New("second executor unavailable")
			planner.failures = map[string]error{"two": failure}
			sender := &immediateSender{}
			k.Sender = sender
			outcomes := map[string]string{}
			k.Observe = func(name, outcome string) { outcomes[name] = outcome }
			if err := k.Tick(t.Context()); !errors.Is(err, failure) {
				t.Fatalf("candidate failure lost: %v", err)
			}
			if outcomes["one"] != "ok" || outcomes["two"] != "error" {
				t.Fatalf("incorrect member outcomes: %v", outcomes)
			}
			wantSends := 1
			if mode == "simulate" {
				wantSends = 0
			}
			if len(sender.requests) != wantSends || len(planner.visits) != 1 || k.Pending() {
				t.Fatalf("healthy work blocked or candidate retried: sends=%d prepares=%d pending=%v", len(sender.requests), len(planner.visits), k.Pending())
			}
		})
	}
}

func TestRAMDrainAdvancesWaitingExternalTaskOnce(t *testing.T) {
	k, planner, pending := runtimeHarness(t)
	plan := planner.plans["one"]
	calls := 0
	plan.Outputs[0][0].Task = provider.TaskFunc(func(context.Context, provider.Snapshot) (provider.Progress, error) {
		calls++
		return provider.Progress{}, nil
	})
	planner.plans["one"] = plan
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	addRuntimeStrategy(t, k, planner, "two", 0x11, 0x21)
	addRuntimeStrategy(t, k, planner, "three", 0x12, 0x22)
	for _, name := range []string{"two", "three"} {
		planner.plans[name].Outputs[0][0].Task = nil
	}
	sender := &immediateSender{runtimeSender: *pending}
	sender.result = confirmedResult()
	k.Sender = sender
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(sender.requests) != 3 || !k.Pending() {
		t.Fatalf("task calls=%d sends=%d pending=%v", calls, len(sender.requests), k.Pending())
	}
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(sender.requests) != 3 {
		t.Fatal("waiting task was starved or repeated during a drain")
	}
}
func (s *runtimeSender) Busy() bool { return s.busy }
func runtimeHarness(t *testing.T) (*Keeper, *runtimePlanner, *runtimeSender) {
	t.Helper()
	account, executor, caller := common.HexToAddress("0x10"), common.HexToAddress("0x20"), common.HexToAddress("0x30")
	plan := Plan{Snapshot: provider.Snapshot{Account: account, Executor: executor, Caller: caller}, Recipe: recipes.Snapshot{Account: account, Executor: executor, Caller: caller}, Calldata: compositionCalldata(t, common.HexToAddress("0x40")), Outputs: [][]provider.Output{{{}}}}
	p := &runtimePlanner{plans: map[string]Plan{"one": plan}}
	s := &runtimeSender{}
	k := &Keeper{Planner: p, Sender: s, Mode: "send", OperationTimeout: time.Second, Log: logr.Discard(), Strategies: []Strategy{{Config: Config{Name: "one", Executor: executor.Hex(), Account: account.Hex(), Interval: time.Hour}, Providers: []Provider{&testProvider{}}}}}
	return k, p, s
}
func confirmedResult() *transaction.ExecutionResult {
	hash := common.HexToHash("0x123")
	return &transaction.ExecutionResult{Hash: hash, Execution: &provider.Execution{TxHash: hash, BlockNumber: big.NewInt(4), BlockHash: common.HexToHash("0x456")}}
}
func TestRAMRejectsAmbiguousStrategyNamesBeforeWork(t *testing.T) {
	for _, mode := range []string{"send", "simulate"} {
		for _, name := range []string{"empty", "duplicate"} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				k, p, sender := runtimeHarness(t)
				k.Mode = mode
				if name == "empty" {
					k.Strategies[0].Config.Name = ""
				} else {
					k.Strategies = append(k.Strategies, k.Strategies[0])
				}
				if err := k.Tick(t.Context()); err == nil {
					t.Fatal("ambiguous settlement identity accepted")
				}
				if len(p.visits) != 0 || len(sender.requests) != 0 || k.Pending() {
					t.Fatal("invalid strategy names started work")
				}
			})
		}
	}
}
func TestRAMPendingRetainsOneImmutableExecution(t *testing.T) {
	for _, failure := range []string{"pending", "broadcast timeout", "receipt error"} {
		t.Run(failure, func(t *testing.T) {
			k, p, s := runtimeHarness(t)
			if failure == "broadcast timeout" {
				s.submitErr = context.DeadlineExceeded
			}
			_ = k.Tick(t.Context())
			if failure == "receipt error" {
				s.pollErr = errors.New("RPC unavailable")
			}
			_ = k.Tick(t.Context())
			if !k.Pending() || len(p.visits) != 1 || len(s.requests) != 1 {
				t.Fatalf("lost ownership: pending=%v prepares=%d sends=%d", k.Pending(), len(p.visits), len(s.requests))
			}
		})
	}
}
func TestRAMSupersededExecutionReplansWithoutSettlement(t *testing.T) {
	k, p, s := runtimeHarness(t)
	plan := p.plans["one"]
	settled := false
	plan.Outputs[0][0].Task = provider.TaskFunc(func(context.Context, provider.Snapshot) (provider.Progress, error) {
		settled = true
		return provider.Progress{Done: true}, nil
	})
	p.plans["one"] = plan
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The manager proved an older owned call consumed this nonce, not this plan.
	s.busy = false
	s.pollErr = transaction.ErrNonceConsumed
	if err := k.Tick(t.Context()); !errors.Is(err, transaction.ErrNonceConsumed) {
		t.Fatalf("superseded result: %v", err)
	}
	if k.Pending() || settled || len(p.visits) != 1 {
		t.Fatalf("superseded plan retained or settled: pending=%v settled=%v prepares=%d", k.Pending(), settled, len(p.visits))
	}
	s.pollErr = nil
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(p.visits) != 2 || len(s.requests) != 2 || !k.Pending() || settled {
		t.Fatal("superseded execution was not freshly planned")
	}
}
func TestRAMSettlementReservesAccountAndRetriesTask(t *testing.T) {
	k, p, s := runtimeHarness(t)
	plan := p.plans["one"]
	calls := 0
	plan.Outputs[0][0].Task = provider.TaskFunc(func(_ context.Context, s provider.Snapshot) (provider.Progress, error) {
		calls++
		if s.Execution == nil {
			t.Fatal("task started before canonical authorization")
		}
		return provider.Progress{Done: calls > 1}, nil
	})
	p.plans["one"] = plan
	other := k.Strategies[0]
	other.Config.Name = "two"
	other.Config.Executor = common.HexToAddress("0x21").Hex()
	k.Strategies = append(k.Strategies, other)
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("published before confirmation")
	}
	s.result = confirmedResult()
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(p.visits) != 1 || !k.Pending() {
		t.Fatalf("reservation lost: calls=%d prepares=%d", calls, len(p.visits))
	}
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || k.Pending() {
		t.Fatalf("task did not settle: %d", calls)
	}
}
func TestRAMRevertRetriesAfterBackoff(t *testing.T) {
	k, p, s := runtimeHarness(t)
	revert := func() {
		t.Helper()
		if err := k.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.result = confirmedResult()
		s.result.Reverted = true
		if err := k.Tick(t.Context()); err == nil {
			t.Fatal("revert hidden")
		}
	}
	revert()
	_ = k.Tick(t.Context())
	if len(p.visits) != 1 || len(s.requests) != 1 || k.Pending() || k.reverts["one"] != 1 {
		t.Fatal("reverted recipe repeated before its backoff")
	}
	if wait := time.Until(k.next["one"]); wait <= 59*time.Minute || wait > time.Hour {
		t.Fatalf("first retry in %s, want the one-hour interval", wait)
	}
	// Once the backoff passes, the strategy is prepared and sent again.
	k.next["one"] = time.Now()
	revert()
	if len(p.visits) != 2 || len(s.requests) != 2 || k.reverts["one"] != 2 {
		t.Fatalf("strategy not retried after its backoff: prepares=%d sends=%d", len(p.visits), len(s.requests))
	}
	// A confirmed transaction clears the count.
	k.next["one"] = time.Now()
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.result = confirmedResult()
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, counted := k.reverts["one"]; counted {
		t.Fatal("a confirmed transaction kept the revert count")
	}
}

func TestKeeperHonorsLongStrategyInterval(t *testing.T) {
	for name, reverted := range map[string]bool{"settled": false, "reverted": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k, planner, sender := runtimeHarness(t)
				k.Strategies[0].Config.Interval = 6 * time.Hour
				if err := k.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				sender.result = confirmedResult()
				sender.result.Reverted = reverted
				if err := k.Tick(t.Context()); (err != nil) != reverted {
					t.Fatalf("unexpected confirmation outcome: %v", err)
				}
				addRuntimeStrategy(t, k, planner, "claim", 0x11, 0x21)
				k.Strategies[1].Config.Interval = time.Minute
				time.Sleep(2 * time.Hour)
				if err := k.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(planner.visits[len(planner.visits)-1], []string{"claim"}) {
					t.Fatalf("only the claim should be eligible, got %v", planner.visits)
				}
				sender.result = confirmedResult()
				time.Sleep(4 * time.Hour)
				if err := k.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(planner.visits[len(planner.visits)-1], []string{"one"}) {
					t.Fatalf("executor should be eligible after six hours, got %v", planner.visits)
				}
			})
		})
	}
}

func TestKeeperHoldsReadyWorkForLowerFees(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, planner, sender := runtimeHarness(t)
		ready, feeErr := false, error(nil)
		k.FeeReady, k.MaxFeeWait = func(context.Context) (bool, error) { return ready, feeErr }, 12*time.Hour
		outcomes := map[string]string{}
		k.Observe = func(name, outcome string) { outcomes[name] = outcome }
		tick := func(sent int) {
			t.Helper()
			if err := k.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(sender.requests) != sent {
				t.Fatalf("sent %d transactions, want %d", len(sender.requests), sent)
			}
		}
		work := planner.plans
		planner.failures = map[string]error{"broken": errors.New("broken")}
		k.Strategies = append(k.Strategies, Strategy{Config: Config{Name: "broken", Executor: common.Address{9}.Hex(), Account: common.Address{8}.Hex()}})
		if err := k.Tick(t.Context()); err == nil || onlyNotReady(err) || outcomes["one"] != "idle" || outcomes["broken"] != "error" {
			t.Fatalf("holding work hid another failure: %v, %v", err, outcomes)
		}
		planner.failures, k.Strategies = nil, k.Strategies[:1]
		time.Sleep(11 * time.Hour)
		tick(0)
		// Vanished work resets the wait for whatever becomes ready next.
		planner.plans = nil
		tick(0)
		planner.plans = work
		time.Sleep(2 * time.Hour)
		tick(0)
		feeErr = errors.New("rpc down")
		if err := k.Tick(t.Context()); !errors.Is(err, feeErr) || len(sender.requests) != 0 {
			t.Fatalf("unreadable fees must fail the tick without sending: %v", err)
		}
		feeErr = nil
		time.Sleep(12*time.Hour - time.Second)
		tick(0)
		time.Sleep(time.Second)
		tick(1)
		if outcomes["one"] != "idle" {
			t.Fatal("submission was observed before settlement")
		}
		// The next work is held again, then sent as soon as fees fall.
		sender.result = confirmedResult()
		planner.plans = nil
		tick(1)
		time.Sleep(2 * time.Hour)
		tick(1)
		planner.plans = work
		tick(1)
		ready = true
		tick(2)
	})
}

func TestRevertBackoff(t *testing.T) {
	for _, tc := range []struct {
		interval time.Duration
		reverts  int
		want     time.Duration
	}{
		{0, 1, time.Minute},
		{15 * time.Second, 1, time.Minute},
		{15 * time.Second, 3, 4 * time.Minute},
		{10 * time.Minute, 2, 20 * time.Minute},
		{10 * time.Minute, 20, time.Hour},
		{2 * time.Hour, 1, time.Hour},
	} {
		if got := revertBackoff(tc.interval, tc.reverts); got != tc.want {
			t.Fatalf("revertBackoff(%s, %d) = %s, want %s", tc.interval, tc.reverts, got, tc.want)
		}
	}
}
func TestRAMIdleAndInvalidPreparationRemainDistinct(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{{provider.ErrNotReady, "idle"}, {errors.New("bad proof"), ""}} {
		k, p, s := runtimeHarness(t)
		p.err = tc.err
		outcome := ""
		k.Observe = func(_, o string) { outcome = o }
		err := k.Tick(t.Context())
		if (err == nil) != (tc.want == "idle") || outcome != tc.want || len(s.requests) != 0 {
			t.Fatalf("outcome=%s err=%v", outcome, err)
		}
	}
}

func TestRAMPendingTransactionDoesNotStarveExternalSettlement(t *testing.T) {
	k, p, sender := runtimeHarness(t)
	plan := p.plans["one"]
	calls := 0
	plan.Outputs[0][0].Task = provider.TaskFunc(func(context.Context, provider.Snapshot) (provider.Progress, error) {
		calls++
		return provider.Progress{}, nil
	})
	p.plans["one"] = plan
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	other := k.Strategies[0]
	other.Config.Name = "two"
	other.Config.Account = common.HexToAddress("0x11").Hex()
	other.Config.Executor = common.HexToAddress("0x21").Hex()
	second := freezeExecution(ExecutionPlan{Members: []PlanMember{{Plan: plan}}}).Members[0].Plan
	second.Snapshot.Account, second.Recipe.Account = common.HexToAddress(other.Config.Account), common.HexToAddress(other.Config.Account)
	second.Snapshot.Executor, second.Recipe.Executor = common.HexToAddress(other.Config.Executor), common.HexToAddress(other.Config.Executor)
	second.Outputs[0][0].Task = nil
	p.plans["two"] = second
	k.Strategies = append(k.Strategies, other)
	sender.result = confirmedResult()
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sender.requests) != 2 || calls != 1 {
		t.Fatal("second account not admitted")
	}
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(sender.requests) != 2 {
		t.Fatal("pending signer starved earlier external task")
	}
}

func TestSimulateObservesOnlySelectedAndFailedStrategies(t *testing.T) {
	k, p, _ := runtimeHarness(t)
	k.Mode = "simulate"
	addRuntimeStrategy(t, k, p, "two", 0x11, 0x21)
	var outcomes []string
	k.Observe = func(name, outcome string) {
		outcomes = append(outcomes, name+"/"+outcome)
	}
	if err := k.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(outcomes, []string{"one/ok"}) {
		t.Fatalf("unexpected per-strategy simulation outcomes: %v", outcomes)
	}
}

func TestConfirmedMembersRetainReceiptOnlyForSettlementTasks(t *testing.T) {
	k, p, _ := runtimeHarness(t)
	k.settlements = map[string]*settlement{}
	addRuntimeStrategy(t, k, p, "two", 0x11, 0x21)
	addRuntimeStrategy(t, k, p, "three", 0x12, 0x22)
	k.active = &ExecutionPlan{}
	for i, s := range k.Strategies {
		plan := p.plans[s.Config.Name]
		if i > 0 {
			plan.Outputs[0][0].Task = provider.TaskFunc(func(context.Context, provider.Snapshot) (provider.Progress, error) { return provider.Progress{}, nil })
		}
		k.active.Members = append(k.active.Members, PlanMember{Name: s.Config.Name, Plan: plan})
	}
	result := confirmedResult()
	if err := k.complete(result); err != nil {
		t.Fatal(err)
	}
	a, b := k.settlements["two"].execution, k.settlements["three"].execution
	if k.settlements["one"].execution != nil || a == nil || a != b || a == result.Execution {
		t.Fatal("expected one privately owned receipt shared by the two task members")
	}
}

func TestKeeperGroupReplansOnlyAfterDefiniteNonInclusion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cause        error
		busy, retain bool
	}{
		{"confirmed bundle expiry", transaction.ErrBundleExpired, false, false},
		{"superseded by confirmed nonce", transaction.ErrNonceConsumed, false, false},
		{"nonce observation still pending", transaction.ErrNonceConsumed, true, true},
		{"ambiguous observation", context.DeadlineExceeded, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, _, _ := runtimeHarness(t)
			sender := &runtimeGroupSender{}
			k.Sender = sender
			if err := k.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			ticket := sender.tickets[0]
			ticket.busy, ticket.pollErr = tc.busy, tc.cause
			if err := k.Tick(t.Context()); !errors.Is(err, tc.cause) {
				t.Fatalf("poll error %v", err)
			}
			if k.Pending() != tc.retain || len(sender.group) != 1 {
				t.Fatalf("pending=%t submissions=%d", k.Pending(), len(sender.group))
			}
			if !tc.retain {
				if err := k.Tick(t.Context()); err != nil || len(sender.group) != 2 {
					t.Fatalf("fresh group after definitive outcome: submissions=%d err=%v", len(sender.group), err)
				}
			}
		})
	}
}

func TestKeeperRejectsUnusableGroupReceiptWithoutLosingOwnership(t *testing.T) {
	for _, mode := range []string{"missing execution", "mismatched hash", "invalid block"} {
		t.Run(mode, func(t *testing.T) {
			k, _, _ := runtimeHarness(t)
			sender := &runtimeGroupSender{}
			k.Sender = sender
			if err := k.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			receipt := confirmedResult()
			switch mode {
			case "missing execution":
				receipt.Execution = nil
			case "mismatched hash":
				receipt.Hash = common.Hash{99}
			case "invalid block":
				receipt.Execution.BlockNumber = nil
			}
			sender.tickets[0].result = receipt
			if err := k.Tick(t.Context()); err == nil || !k.Pending() || len(k.settlements) != 0 || len(sender.group) != 1 {
				t.Fatalf("receipt outcome err=%v pending=%t settlements=%d submissions=%d", err, k.Pending(), len(k.settlements), len(sender.group))
			}
		})
	}
}
