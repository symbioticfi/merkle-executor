package keeper

import (
	"bytes"
	"context"
	"errors"
	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
	"github.com/symbioticfi/merkle-executor/sdk/transaction"
)

type failingTargets struct {
	testProvider
	err error
}

func (p failingTargets) ExclusiveOutputTargets(provider.Output) (map[string]common.Address, error) {
	return nil, p.err
}

func TestReceiptAttributionRejectsInvalidEnvelopes(t *testing.T) {
	for _, mode := range []string{"identity", "provider count", "no outputs", "target error", "zero target", "uninspectable", "wrong target", "unconfigured"} {
		t.Run(mode, func(t *testing.T) {
			k, p, _ := runtimeHarness(t)
			plan := p.plans["one"]
			s := k.Strategies[0]
			target := common.Address{77}
			s.Providers = []Provider{&exclusiveProvider{claims: map[string]common.Address{"0:0": target}}}
			plan.Calldata = compositionCalldata(t, target)
			fault := errors.New("output parser failed")
			name := s.Config.Name
			switch mode {
			case "identity":
				plan.Snapshot.Account = common.Address{}
			case "provider count":
				plan.Outputs = nil
			case "no outputs":
				plan.Outputs[0] = nil
			case "target error":
				s.Providers[0] = &failingTargets{err: fault}
			case "zero target":
				s.Providers[0] = &exclusiveProvider{claims: map[string]common.Address{"0:0": {}}}
			case "uninspectable":
				plan.Calldata = nil
			case "wrong target":
				plan.Calldata = compositionCalldata(t, common.Address{1})
			case "unconfigured":
				name = "unknown"
			}
			batch := ExecutionPlan{Members: []PlanMember{{Name: name, Plan: plan}}}
			err := validateExecutionComposition(batch, []Strategy{s})
			if err == nil || mode == "target error" && !errors.Is(err, fault) {
				t.Fatal("invalid attribution accepted", err)
			}
			if mode != "identity" && mode != "unconfigured" {
				err = ValidatePlanComposition(plan.Calldata, s.Providers, plan.Outputs)
				if err == nil || mode == "target error" && !errors.Is(err, fault) {
					t.Fatal("invalid immutable attribution accepted", err)
				}
			}
		})
	}
	r, tree := mutableInputFixture(t)
	claims := []RecipeRequirements{{ExclusiveTargets: map[string]common.Address{"0:0": tree.Leaves[0].Target}}}
	if err := ValidateRecipeComposition(r, nil, claims); err == nil {
		t.Fatal("unverified tree accepted")
	}
	if err := ValidateRecipeComposition(r, tree, append(claims, claims...)); err == nil {
		t.Fatal("exclusive target shared across providers")
	}
}

type planningHook struct {
	*runtimePlanner
	prepare    func(context.Context, []Strategy) (ExecutionPlan, error)
	confirmErr error
}

func (p planningHook) PrepareExecution(ctx context.Context, s []Strategy) (ExecutionPlan, error) {
	return p.prepare(ctx, s)
}
func (p planningHook) ConfirmedSnapshot(ctx context.Context, s provider.Snapshot) (provider.Snapshot, error) {
	if p.confirmErr != nil {
		return provider.Snapshot{}, p.confirmErr
	}
	return p.runtimePlanner.ConfirmedSnapshot(ctx, s)
}

type groupHook struct {
	runtimeSender
	submit func([]transaction.ExecutionRequest) ([]transaction.ExecutionTicket, error)
}

func (p *groupHook) SubmitGroup(_ context.Context, r []transaction.ExecutionRequest) ([]transaction.ExecutionTicket, error) {
	return p.submit(r)
}

type unsignedRefusal struct{ runtimeSender }

func (s *unsignedRefusal) Submit(context.Context, transaction.ExecutionRequest) error {
	return transaction.ErrStopped
}

func TestKeeperHandlesPartialGroupPlanningAndAdmission(t *testing.T) {
	for _, mode := range []string{"idle suffix", "failed suffix", "empty suffix", "invalid identity", "unroutable", "sender rejection", "lost tickets", "group limit"} {
		t.Run(mode, func(t *testing.T) {
			k, p, _ := runtimeHarness(t)
			addRuntimeStrategy(t, k, p, "two", 2, 3)
			if mode == "group limit" {
				for i := 3; i <= transaction.MaxExecutionGroup+1; i++ {
					addRuntimeStrategy(t, k, p, big.NewInt(int64(i)).String(), byte(i+6), byte(i+35))
				}
			}
			fault := errors.New("unavailable suffix")
			k.Planner = planningHook{runtimePlanner: p, prepare: func(ctx context.Context, ss []Strategy) (ExecutionPlan, error) {
				plan, err := p.PrepareExecution(ctx, ss)
				if len(p.visits) == 2 {
					switch mode {
					case "failed suffix":
						return ExecutionPlan{}, fault
					case "empty suffix":
						return ExecutionPlan{}, nil
					case "idle suffix":
						return ExecutionPlan{}, provider.ErrNotReady
					case "invalid identity":
						plan.Members[0].Plan.Snapshot.Executor = common.Address{}
					case "unroutable":
						plan.To = common.Address{87}
					}
				}
				return plan, err
			}}
			var sent int
			k.Sender = &groupHook{submit: func(req []transaction.ExecutionRequest) ([]transaction.ExecutionTicket, error) {
				sent = len(req)
				if mode == "sender rejection" {
					return nil, fault
				}
				if mode == "lost tickets" {
					return nil, nil
				}
				tickets := make([]transaction.ExecutionTicket, len(req))
				for i := range tickets {
					tickets[i] = &runtimeExecutionTicket{runtimeSender{busy: true}}
				}
				return tickets, nil
			}}
			err := k.Tick(t.Context())
			switch mode {
			case "group limit":
				if err != nil || sent != transaction.MaxExecutionGroup || len(k.group) != sent {
					t.Fatal(sent, err)
				}
			case "unroutable":
				if err == nil || sent != 0 || k.Pending() {
					t.Fatal(sent, err)
				}
			case "sender rejection":
				if !errors.Is(err, fault) || k.Pending() {
					t.Fatal(err)
				}
			case "lost tickets":
				if err == nil || !k.Pending() {
					t.Fatal(err)
				}
				if err = k.Tick(t.Context()); err != nil || len(k.group) != sent {
					t.Fatal(err)
				}
			default:
				if (err == nil) != (mode == "idle suffix") || sent != 1 || !k.Pending() {
					t.Fatal(sent, err)
				}
			}
		})
	}
}

func TestKeeperRejectsUnownedAndUnroutableWork(t *testing.T) {
	for _, mode := range []string{"missing planner", "missing sender", "unowned sender", "invalid plan", "bad route", "unsigned refusal", "concurrent tick"} {
		t.Run(mode, func(t *testing.T) {
			k, p, s := runtimeHarness(t)
			switch mode {
			case "missing planner":
				k.Planner = nil
			case "missing sender":
				k.Sender = nil
			case "unowned sender":
				s.busy = true
			case "invalid plan":
				plan := p.plans["one"]
				plan.Recipe.Executor = common.Address{}
				p.plans["one"] = plan
			case "bad route":
				k.Planner = planningHook{runtimePlanner: p, prepare: func(ctx context.Context, ss []Strategy) (ExecutionPlan, error) {
					plan, err := p.PrepareExecution(ctx, ss)
					plan.To = common.Address{55}
					return plan, err
				}}
			case "unsigned refusal":
				k.Sender = &unsignedRefusal{}
			case "concurrent tick":
				entered := make(chan struct{})
				release := make(chan struct{})
				k.Planner = planningHook{runtimePlanner: p, prepare: func(context.Context, []Strategy) (ExecutionPlan, error) {
					close(entered)
					<-release
					return ExecutionPlan{}, provider.ErrNotReady
				}}
				done := make(chan error, 1)
				go func() { done <- k.Tick(t.Context()) }()
				<-entered
				err := k.Tick(t.Context())
				close(release)
				if err == nil || <-done != nil {
					t.Fatal("concurrent iteration entered planning")
				}
				return
			}
			if err := k.Tick(t.Context()); err == nil || k.Pending() || len(s.requests) != 0 {
				t.Fatalf("mode %s submitted unsigned plan: %v", mode, err)
			}
		})
	}
}

func TestSettlementRetriesOnlyIncompleteTasksAfterSnapshotFailure(t *testing.T) {
	k, p, _ := runtimeHarness(t)
	s := &immediateSender{}
	k.Sender = s
	fault := errors.New("missing confirmed snapshot")
	hook := planningHook{runtimePlanner: p, prepare: p.PrepareExecution, confirmErr: fault}
	k.Planner = &hook
	first, second := 0, 0
	plan := p.plans["one"]
	plan.Outputs[0] = []provider.Output{
		{Task: provider.TaskFunc(func(context.Context, provider.Snapshot) (provider.Progress, error) {
			first++
			return provider.Progress{Done: true}, nil
		})},
		{Task: provider.TaskFunc(func(context.Context, provider.Snapshot) (provider.Progress, error) {
			second++
			return provider.Progress{Done: second >= 2}, nil
		})},
	}
	p.plans["one"] = plan
	if err := k.Tick(t.Context()); !errors.Is(err, fault) || first+second != 0 || !k.Pending() {
		t.Fatal(first, second, err)
	}
	hook.confirmErr = nil
	for i := 0; i < 2; i++ {
		if err := k.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if k.Pending() || first != 1 || second != 2 {
		t.Fatal(first, second)
	}
}

func TestPlanningCancellationBeforeSubmission(t *testing.T) {
	k, p, s := runtimeHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := k.prepareAndSubmit(ctx, k.Strategies); !errors.Is(err, context.Canceled) || len(p.visits) != 0 || len(s.requests) != 0 {
		t.Fatal(err)
	}
}

type failingProvider struct {
	declaredProvider
	requirementErr, prepareErr error
}

func (f failingProvider) RecipeRequirements(s provider.Snapshot, r recipes.Recipe, t *recipes.Tree) (RecipeRequirements, error) {
	if f.requirementErr != nil {
		return RecipeRequirements{}, f.requirementErr
	}
	return f.declaredProvider.RecipeRequirements(s, r, t)
}
func (f failingProvider) PrepareRecipe(ctx context.Context, s provider.Snapshot, r recipes.Recipe, t *recipes.Tree, v map[uint]*big.Int) ([]provider.Output, error) {
	if f.prepareErr != nil {
		return nil, f.prepareErr
	}
	return f.declaredProvider.PrepareRecipe(ctx, s, r, t, v)
}

func TestPlannerAuthenticatesProgramAndResolvesAnchoredInputs(t *testing.T) {
	fault := errors.New("required evidence unavailable")
	input := new(big.Int).Lsh(big.NewInt(1), 216)
	for _, mode := range []string{"configured hash", "missing equality", "anchored amount", "anchor exceeds ceiling", "invalid prefix", "requirements error", "runtime error", "late runtime error", "missing action", "mutable output attribution", "resolution failed", "task prevents repetition", "two phase action"} {
		t.Run(mode, func(t *testing.T) {
			p, r, ss, _ := scaleFixture(t, 1)
			s := r.members[0].Snapshot
			tree := &recipes.Tree{Root: s.Root, ChainID: big.NewInt(1)}
			recipe := r.members[0].Recipe
			runtime := failingProvider{declaredProvider: declaredProvider{outputs: []provider.Output{{}}}}
			strategy := ss[0]
			switch mode {
			case "configured hash":
				strategy.Config.RecipeHash = common.Hash{77}.Hex()
			case "missing equality":
				recipe, tree = mutableInputFixture(t)
				tree.ChainID = big.NewInt(1)
				s.Root = tree.Root
			case "anchored amount", "anchor exceeds ceiling":
				pair := recipes.Arguments("uint256", "uint256")
				word, err := pair.Pack(input, big.NewInt(42))
				if err != nil {
					t.Fatal(err)
				}
				recipe.Steps = [][]byte{append([]byte{recipes.Equal}, word...)}
				if mode == "anchor exceeds ceiling" {
					word, err = pair.Pack(input, big.NewInt(41))
					if err != nil {
						t.Fatal(err)
					}
					recipe.Steps = append(recipe.Steps, append([]byte{recipes.LessOrEqual}, word...))
				}
			case "invalid prefix":
				runtime.requirements.Values = []recipes.Value{{Source: recipes.Result, Value: big.NewInt(9)}}
			case "requirements error":
				runtime.requirementErr = fault
			case "runtime error":
				runtime.prepareErr = fault
			case "late runtime error":
				runtime.requirements.Values = []recipes.Value{{Source: recipes.Literal, Value: big.NewInt(7)}}
				runtime.prepareErr = fault
			case "missing action":
				runtime.outputs[0].SkipSteps = []uint{8}
			case "mutable output attribution":
				strategy.Providers = []Provider{&failingTargets{err: fault}}
			case "resolution failed":
				word, err := recipes.Arguments("uint256", "uint256").Pack(big.NewInt(1), big.NewInt(5))
				if err != nil {
					t.Fatal(err)
				}
				recipe.Steps = [][]byte{append([]byte{recipes.Add}, word...)}
				runtime.requirements.Values = []recipes.Value{{Source: recipes.Result, Value: big.NewInt(0)}}
				p.Chain = struct{ Backend }{r}
			case "task prevents repetition":
				runtime.outputs[0].Task = provider.TaskFunc(func(context.Context, provider.Snapshot) (provider.Progress, error) { return provider.Progress{}, nil })
			case "two phase action":
				runtime.requirements = RecipeRequirements{Actions: []string{"0:0"}, Values: []recipes.Value{{Source: recipes.Literal, Value: big.NewInt(7)}}}
			}
			if mode != "mutable output attribution" {
				strategy.Providers = []Provider{runtime}
			}
			plan, repeat, err := p.buildPlan(t.Context(), strategy, s, recipe, tree)
			switch mode {
			case "anchored amount":
				want, _, e := recipes.Assemble(recipe, tree, map[uint]string{0: "42"}, nil, nil)
				if err != nil || e != nil || !bytes.Equal(want, plan.Calldata) {
					t.Fatalf("anchored amount differs: %v %v", err, e)
				}
			case "two phase action", "task prevents repetition":
				if err != nil || repeat || len(plan.Calldata) == 0 {
					t.Fatalf("unexpected repetition %v, %v", repeat, err)
				}
			case "mutable output attribution", "runtime error", "late runtime error", "requirements error":
				if !errors.Is(err, fault) {
					t.Fatalf("lost failure: %v", err)
				}
			default:
				if err == nil {
					t.Fatal("invalid plan accepted")
				}
			}
		})
	}
}

type unavailableConfirmation struct {
	*confirmationChain
	failAt, count int
	malformed     bool
	err           error
}

func (r *unavailableConfirmation) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	r.count++
	if r.count == r.failAt {
		if r.malformed {
			return &types.Header{}, nil
		}
		return nil, r.err
	}
	return r.confirmationChain.HeaderByNumber(ctx, n)
}
func TestConfirmationRequiresSuccessfulNumberedWitnessRecheck(t *testing.T) {
	fault := errors.New("confirmation read failed")
	for _, mode := range []string{"initial head", "numbered witness", "witness recheck", "malformed recheck"} {
		t.Run(mode, func(t *testing.T) {
			reader := &unavailableConfirmation{confirmationChain: newConfirmationChain(), err: fault}
			p := &Planner{Chain: reader, Confirmations: 2}
			if mode == "initial head" {
				reader.failAt = 1
			}
			s, err := p.ConfirmedSnapshot(t.Context(), provider.Snapshot{})
			if mode == "initial head" {
				if !errors.Is(err, fault) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			reader.failAt = reader.count + 1
			if mode != "numbered witness" {
				reader.failAt++
			}
			reader.malformed = mode == "malformed recheck"
			err = p.VerifyConfirmedSnapshot(t.Context(), s)
			if err == nil || (!reader.malformed && !errors.Is(err, fault)) {
				t.Fatal(err)
			}
		})
	}
}

type admissionStageReader struct {
	*plannerScaleReader
	headerFail      func(*big.Int) (*types.Header, error)
	codeErr         error
	probeErr        error
	afterDelegation bool
}

func (r *admissionStageReader) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	return r.headerFail(n)
}
func (r *admissionStageReader) CodeAt(ctx context.Context, a common.Address, n *big.Int) ([]byte, error) {
	if a == r.members[0].Snapshot.Caller {
		r.afterDelegation = true
	}
	if r.codeErr != nil {
		return nil, r.codeErr
	}
	return r.plannerScaleReader.CodeAt(ctx, a, n)
}
func (r *admissionStageReader) CallContractWithCode(ctx context.Context, msg ethereum.CallMsg, n *big.Int, code []byte) ([]byte, error) {
	if r.probeErr != nil {
		return nil, r.probeErr
	}
	return r.plannerScaleReader.CallContractWithCode(ctx, msg, n, code)
}
func TestPlannerDiscoveryAndAdmissionFailureScopes(t *testing.T) {
	fault := errors.New("RPC unavailable")
	for _, mode := range []string{"empty schedule", "duplicate names", "discovery", "delegation", "gas head", "invalid gas head", "cancel before candidate", "cancel after build", "provider idle", "provider failure", "mixed provider error", "repeat error"} {
		t.Run(mode, func(t *testing.T) {
			p, r, ss, _ := scaleFixture(t, 2)
			reader := &admissionStageReader{plannerScaleReader: r}
			p.Chain = reader
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// Discovery reads latest, the recipe event block and canonical head before gas budgeting.
			reader.headerFail = func(n *big.Int) (*types.Header, error) {
				if mode == "discovery" {
					return nil, fault
				}
				if n != nil && reader.afterDelegation {
					switch mode {
					case "gas head":
						return nil, fault
					case "invalid gas head":
						return &types.Header{}, nil
					case "cancel before candidate":
						cancel()
					}
				}
				return r.header, nil
			}
			switch mode {
			case "empty schedule":
				ss = nil
			case "duplicate names":
				ss[1].Config.Name = ss[0].Config.Name
			case "delegation":
				reader.codeErr = fault
			case "cancel after build":
				ss = ss[:1]
				ss[0].Providers = []Provider{&cancelPreparation{cancel: cancel}}
			case "provider idle", "provider failure", "mixed provider error":
				e := fault
				if mode == "mixed provider error" {
					e = errors.Join(provider.ErrNotReady, fault)
				}
				if mode == "provider idle" {
					e = provider.ErrNotReady
				}
				ss = ss[:1]
				ss[0].Providers = []Provider{failingProvider{prepareErr: e}}
			case "repeat error":
				reader.probeErr = fault
				ss = ss[:1]
			}
			plan, err := p.PrepareExecution(ctx, ss)
			if err == nil || len(plan.Members) != 0 {
				t.Fatalf("unproven envelope accepted: %v", err)
			}
			switch mode {
			case "empty schedule", "provider idle":
				if !errors.Is(err, provider.ErrNotReady) || len(plan.Failures) != 0 {
					t.Fatal(plan.Failures, err)
				}
			case "discovery", "delegation", "gas head":
				if !errors.Is(err, fault) || len(plan.Failures) != 0 {
					t.Fatal(plan.Failures, err)
				}
			case "repeat error":
				if plan.Failures[ss[0].Config.Name] == nil {
					t.Fatal("missing executor diagnostic")
				}
			case "provider failure", "mixed provider error":
				if !errors.Is(plan.Failures[ss[0].Config.Name], fault) {
					t.Fatal(plan.Failures, err)
				}
			case "cancel before candidate", "cancel after build":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			}
		})
	}
}

type cancelPreparation struct {
	testProvider
	cancel context.CancelFunc
}

func (p cancelPreparation) RecipeRequirements(provider.Snapshot, recipes.Recipe, *recipes.Tree) (RecipeRequirements, error) {
	p.cancel()
	return RecipeRequirements{}, provider.ErrNotReady
}

func TestDirectFitTrimsProviderOutputsWithRepeatedCalls(t *testing.T) {
	p, r, ss, b := scaleFixture(t, 1)
	call := b.Members[0].Plan.Calldata
	var err error
	b.Members[0].Plan.Calldata, err = recipes.Multicall([][]byte{call, call, call})
	if err != nil {
		t.Fatal(err)
	}
	b.Members[0].Plan.Outputs = [][]provider.Output{{{Inputs: map[uint]string{0: "1"}}, {Inputs: map[uint]string{0: "2"}}, {Inputs: map[uint]string{0: "3"}}}}
	fitted, err := p.fit(t.Context(), b, r.members, ss, nil)
	if err != nil || len(fitted.Members) != 1 {
		t.Fatal(err)
	}
	actual := fitted.Members[0].Plan
	if !bytes.Equal(actual.Calldata, call) || len(actual.Outputs[0]) != 1 || actual.Outputs[0][0].Inputs[0] != "1" {
		t.Fatalf("trimmed stale call or output: %+v", actual.Outputs)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.fit(ctx, b, r.members, ss, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestFailedDirectMemberPreservesNamedFailure(t *testing.T) {
	for _, mode := range []string{"unavailable executor", "rejected execution", "transport failure"} {
		t.Run(mode, func(t *testing.T) {
			p, r, ss, b := scaleFixture(t, 1)
			base := r.members[0].Snapshot.Executor
			if mode == "unavailable executor" {
				r.bad = base
				r.deferredError = errors.New("unavailable executor")
			} else {
				failure := "rejected"
				if mode == "transport failure" {
					failure = "transport"
				}
				p.Chain = &reservationReader{plannerScaleReader: r, target: base, mode: failure}
			}
			p.Chain = struct{ Backend }{p.Chain}
			fitted, err := p.fit(t.Context(), b, r.members, ss, nil)
			if err == nil || len(fitted.Members) != 0 {
				t.Fatal(fitted, err)
			}
			if (fitted.Failures[ss[0].Config.Name] != nil) != (mode != "transport failure") {
				t.Fatal(fitted.Failures, err)
			}
		})
	}
}

func TestSendModeReportsMixedIdleAndPlannerFailure(t *testing.T) {
	k, p, s := runtimeHarness(t)
	fault := errors.New("confirmation source unavailable")
	p.err = errors.Join(provider.ErrNotReady, fault)
	if err := k.Tick(t.Context()); !errors.Is(err, fault) || len(s.requests) != 0 || k.Pending() {
		t.Fatalf("lost shared planning failure: %v", err)
	}
}
