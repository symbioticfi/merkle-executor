package recipes

import (
	"bytes"
	"context"
	"math/big"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

// Record each pinned grant read, unchanged-code simulation and result probe independently.
type routeSimulationReader struct {
	revertAfter int
	*fakeReader
	t                           *testing.T
	block                       uint64
	grant                       bool
	code, result                []byte
	codeErr, exactErr, probeErr error
	exact, probes               []ethereum.CallMsg
	overrideSets                []map[common.Address][]byte
	runtimeReads                []common.Address
}

func (r *routeSimulationReader) checkBlock(block *big.Int) {
	r.t.Helper()
	if block == nil || !block.IsUint64() || block.Uint64() != r.block {
		r.t.Fatalf("unexpected block %v", block)
	}
}
func (r *routeSimulationReader) CodeAt(_ context.Context, a common.Address, block *big.Int) ([]byte, error) {
	r.checkBlock(block)
	r.runtimeReads = append(r.runtimeReads, a)
	return r.code, r.codeErr
}
func (r *routeSimulationReader) CallContract(_ context.Context, m ethereum.CallMsg, block *big.Int) ([]byte, error) {
	r.checkBlock(block)
	method := accessmanager.NewAccessManager().GetABI().Methods["canCall"]
	if bytes.HasPrefix(m.Data, method.ID) {
		return method.Outputs.Pack(r.grant, uint32(0))
	}
	r.exact = append(r.exact, m)
	if r.revertAfter > 0 && len(r.exact) > r.revertAfter {
		return nil, repeatedProbeError{}
	}
	return nil, r.exactErr
}
func (r *routeSimulationReader) CallContractWithCode(_ context.Context, m ethereum.CallMsg, block *big.Int, code []byte) ([]byte, error) {
	r.checkBlock(block)
	r.probes = append(r.probes, m)
	r.overrideSets = append(r.overrideSets, map[common.Address][]byte{*m.To: code})
	return r.result, r.probeErr
}
func (r *routeSimulationReader) CallContractWithCodeOverrides(_ context.Context, m ethereum.CallMsg, block *big.Int, codes map[common.Address][]byte) ([]byte, error) {
	r.checkBlock(block)
	r.probes = append(r.probes, m)
	r.overrideSets = append(r.overrideSets, codes)
	return r.result, r.probeErr
}

func routeSimulationFixture(t *testing.T) (*routeSimulationReader, Snapshot, []byte, []byte) {
	t.Helper()
	recipe := Recipe{Steps: [][]byte{manageStep(t, common.Hash{1}, literal(1), nil)}}
	call := executorABI.PackExecute(nil, recipe.Steps, nil, [][]byte{{}})
	returned := pack(t, executorABI.GetABI().Methods["execute"].Outputs, []*big.Int{new(big.Int)})
	f := fakeChain(t, recipe)
	s := Snapshot{BlockNumber: 10, Executor: f.executor, Caller: f.caller, RecipeHash: f.recipeHash}
	r := &routeSimulationReader{fakeReader: f, t: t, block: s.BlockNumber, grant: true, code: []byte{0x60, 0}, result: pack(t, batchArguments, [][]byte{returned, returned})}
	return r, s, call, returned
}

func TestStatefulBatchSimulationValidatesProbeAndExactEnvelope(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"direct", ""}, {"forwarded", ""}, {"no calls", "at least one"}, {"zero gas", "gas budget"},
		{"different recipe", "authenticated snapshot"}, {"runtime read", "read original executor"}, {"no runtime", "runtime size"},
		{"oversize runtime", "runtime size"}, {"gas overflow", "overflows"}, {"probe failure", "batch simulation RPC failed"},
		{"bad return", "invalid stateful batch result"}, {"short return", "count mismatch"}, {"malformed member", "execution result"},
		{"original revert", "candidate batch is not executable"}, {"grant denied", "immediate"}, {"forwarded gas overflow", "overflows"},
		{"forwarded malformed member", "execution result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s, call, returned := routeSimulationFixture(t)
			calls := [][]byte{call, call}
			gas := uint64(1_000_000)
			switch tc.name {
			case "forwarded", "forwarded gas overflow", "grant denied", "forwarded malformed member":
				s.Sender = common.Address{77}
			}
			switch tc.name {
			case "no calls":
				calls = nil
			case "zero gas":
				gas = 0
			case "different recipe":
				s.RecipeHash = common.Hash{99}
			case "runtime read":
				r.codeErr = errors.New("RPC unavailable")
			case "no runtime":
				r.code = nil
			case "oversize runtime":
				r.code = make([]byte, 24577)
			case "gas overflow", "forwarded gas overflow":
				gas = ^uint64(0)
			case "probe failure":
				r.probeErr = errors.New("RPC unavailable")
			case "bad return":
				r.result = []byte{1}
			case "short return":
				r.result = pack(t, batchArguments, [][]byte{returned})
			case "malformed member", "forwarded malformed member":
				r.result = pack(t, batchArguments, [][]byte{returned, {1}})
			case "original revert":
				r.exactErr = repeatedProbeError{}
			case "grant denied":
				r.grant = false
			}
			got, err := SimulateBatch(t.Context(), r, s, calls, gas)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || got != nil {
					t.Fatalf("returns=%x err=%v", got, err)
				}
				if tc.name == "original revert" && (!BatchRejected(err) || !errors.Is(err, r.exactErr)) {
					t.Fatal("lost revert classification", err)
				}
				return
			}
			if err != nil || len(got) != 2 || !bytes.Equal(got[0], returned) || !bytes.Equal(got[1], returned) || len(r.probes) != 1 || len(r.exact) != 1 {
				t.Fatalf("returns=%x probes=%d exact=%d err=%v", got, len(r.probes), len(r.exact), err)
			}
			to, from := s.Executor, s.Caller
			batch, err := Multicall(calls)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "forwarded" {
				to, from = s.Caller, s.Sender
				batch, err = AccessManagerCalldata(s.Executor, batch)
				if err != nil {
					t.Fatal(err)
				}
			}
			exact, probe := r.exact[0], r.probes[0]
			if *exact.To != to || exact.From != from || exact.Gas != gas || !bytes.Equal(exact.Data, batch) || *probe.To != to || probe.From != from || probe.Gas != gas+batchProbeOverhead || !bytes.Equal(r.overrideSets[0][to], batchRuntime) || len(r.runtimeReads) != 1 || r.runtimeReads[0] != to {
				t.Fatal("original route or probe changed")
			}
		})
	}
}

func TestForwardedPrefixPreservesManagerAndExecutorContext(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"direct", ""}, {"forwarded", ""}, {"colliding addresses", "distinct executor"}, {"no code reader", "reading AccessManager"},
		{"runtime RPC", "read AccessManager code"}, {"empty runtime", "invalid AccessManager runtime"}, {"missing single override", "code-override support"},
		{"missing multiple overrides", "multiple addresses"}, {"prefix revert", "candidate batch is not executable"},
		{"bad probe result", "invalid caller simulation result"}, {"short probe result", "count mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s, call, returned := routeSimulationFixture(t)
			s.Sender = common.Address{77}
			var reader provider.Reader = r
			r.result = pack(t, batchArguments, [][]byte{returned})
			switch tc.name {
			case "direct":
				s.Sender = common.Address{}
				r.result = returned
			case "colliding addresses":
				s.Executor = s.Caller
			case "no code reader":
				reader = r.fakeReader
			case "runtime RPC":
				r.codeErr = errors.New("RPC unavailable")
			case "empty runtime":
				r.code = nil
			case "missing single override":
				s.Sender = common.Address{}
				reader = r.fakeReader
			case "missing multiple overrides":
				reader = &repeatedProbeReader{fakeReader: r.fakeReader}
			case "prefix revert":
				s.Sender = common.Address{}
				r.probeErr = repeatedProbeError{}
			case "bad probe result":
				r.result = []byte{1}
			case "short probe result":
				r.result = pack(t, batchArguments, [][]byte{})
			}
			code := []byte{0x60, 1}
			got, err := callPrefix(t.Context(), reader, s, call, code)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || got != nil {
					t.Fatalf("return=%x err=%v", got, err)
				}
				return
			}
			if err != nil || !bytes.Equal(got, returned) || len(r.probes) != 1 || !bytes.Equal(r.overrideSets[0][s.Executor], code) {
				t.Fatalf("return=%x err=%v", got, err)
			}
			probe := r.probes[0]
			if tc.name == "forwarded" {
				if probe.From != s.Sender || *probe.To != s.Caller || !bytes.HasPrefix(probe.Data, simulateForwardedSelector) || !bytes.Equal(r.overrideSets[0][s.Caller], batchRuntime) {
					t.Fatal("forwarded prefix lost routed caller or runtime")
				}
			} else if probe.From != s.Caller || *probe.To != s.Executor || !bytes.Equal(probe.Data, call) {
				t.Fatal("direct prefix lost caller or calldata")
			}
		})
	}
}

func TestRoutedBatchSimulatesExactAtomicCalls(t *testing.T) {
	for _, mode := range []string{"manager", "direct", "single", "empty", "invalid direct call", "simulation error"} {
		t.Run(mode, func(t *testing.T) {
			r, s, call, _ := routeSimulationFixture(t)
			sender := common.Address{77}
			gas := uint64(900000)
			members := []RoutedExecution{{Call: ExecutorCall{Executor: s.Executor, Data: call}}, {Call: ExecutorCall{Executor: s.Executor, Data: call}}}
			expected, err := Multicall([][]byte{call, call})
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "manager":
				manager := accessmanager.NewAccessManager()
				first, second := manager.PackExecute(s.Executor, call), manager.PackExecute(common.Address{88}, call)
				members = []RoutedExecution{{ExecutorCall{s.Caller, first}, true}, {ExecutorCall{s.Caller, second}, true}}
				expected = manager.PackMulticall([][]byte{first, second})
			case "single":
				members = members[:1]
				expected = call
			case "empty":
				members = nil
			case "invalid direct call":
				members[1].Call.Data = nil
			case "simulation error":
				r.exactErr = errors.New("RPC unavailable")
			}
			got, err := BatchRoutedExecutions(t.Context(), r, members, sender, new(big.Int).SetUint64(s.BlockNumber), gas)
			switch mode {
			case "empty", "invalid direct call":
				if err == nil || len(r.exact) != 0 {
					t.Fatal("invalid batch reached RPC", err)
				}
				return
			case "simulation error":
				if !errors.Is(err, r.exactErr) || len(r.exact) != 1 || got.Data != nil {
					t.Fatal("simulation failure lost", err)
				}
				return
			}
			if err != nil || got.Executor != members[0].Call.Executor || !bytes.Equal(got.Data, expected) {
				t.Fatal("batch changed routing or order", err)
			}
			if mode == "single" {
				if len(r.exact) != 0 {
					t.Fatal("single already-prepared member replayed")
				}
				return
			}
			if len(r.exact) != 1 || r.exact[0].From != sender || *r.exact[0].To != got.Executor || r.exact[0].Gas != gas || !bytes.Equal(r.exact[0].Data, expected) {
				t.Fatal("simulated envelope differs from returned call")
			}
		})
	}
}

func TestBatchExecutionMaintainsApprovalOnceAndStopsOnIdle(t *testing.T) {
	for _, mode := range []string{"maintenance", "forwarded maintenance", "idle", "forwarded corrupt result", "runtime unavailable", "final simulation rejected", "context cancelled", "malformed calldata", "forwarded wrong recipe", "forwarded no gas"} {
		t.Run(mode, func(t *testing.T) {
			r, s, _, returned := routeSimulationFixture(t)
			recipe := Recipe{Steps: [][]byte{step(Approve, pack(t, approveArgs, literal(0), common.Address{1}, common.Address{2}, common.Hash{3}))}}
			if mode == "idle" {
				recipe.Steps[0] = manageStep(t, common.Hash{1}, literal(0), nil)
			}
			s.RecipeHash, _ = HashRecipe(recipe)
			call := executorABI.PackExecute(nil, recipe.Steps, nil, [][]byte{{}})
			r.result = pack(t, batchArguments, [][]byte{returned})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			gas := uint64(1_000_000)
			if strings.HasPrefix(mode, "forwarded") {
				s.Sender = common.Address{77}
			}
			switch mode {
			case "forwarded corrupt result":
				r.result = pack(t, batchArguments, [][]byte{{1}})
			case "runtime unavailable":
				r.code = nil
			case "final simulation rejected":
				s.Sender = common.Address{77}
				r.revertAfter = 1
			case "context cancelled":
				cancel()
			case "malformed calldata":
				call = []byte{1}
			case "forwarded wrong recipe":
				s.RecipeHash = common.Hash{111}
			case "forwarded no gas":
				gas = 0
			}
			got, err := BatchExecution(ctx, r, s, call, gas)
			switch mode {
			case "maintenance", "forwarded maintenance":
				if err != nil || !bytes.Equal(got, call) || len(r.exact) != 2 {
					t.Fatal("approval must simulate once and keep the final single call", err)
				}
			case "idle":
				if !errors.Is(err, provider.ErrNotReady) || got != nil {
					t.Fatal("empty financial cycle not idle", err)
				}
			case "context cancelled":
				if !errors.Is(err, context.Canceled) || len(r.exact) != 0 || len(r.probes) != 0 {
					t.Fatal("cancelled simulation continued", err)
				}
			case "final simulation rejected":
				if !BatchRejected(err) || got != nil || len(r.exact) != 2 {
					t.Fatal("published a rejected final call", err)
				}
			case "forwarded wrong recipe", "forwarded no gas":
				if err == nil || got != nil || len(r.exact) != 0 || len(r.probes) != 0 {
					t.Fatal("invalid batch reached a simulation", err)
				}
			default:
				if err == nil || got != nil {
					t.Fatalf("unexpected selected call %x: %v", got, err)
				}
			}
		})
	}
}

func TestMalformedMulticallFailsBeforeRoutingOrWork(t *testing.T) {
	r, s, call, _ := routeSimulationFixture(t)
	selector := executorABI.GetABI().Methods["multicall"].ID
	badMember := executorABI.PackMulticall([][]byte{{1}})
	okBatch, err := Multicall([][]byte{call, call})
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{selector, badMember} {
		if _, err := RouteExecution(t.Context(), r, s, common.Address{8}, data); err == nil {
			t.Fatal("invalid multicall routed")
		}
		if _, err := AccessManagerCalldata(s.Executor, data); err == nil {
			t.Fatal("invalid multicall wrapped")
		}
		if work, err := HasWork(data, nil); err == nil || work {
			t.Fatal("invalid multicall accepted")
		}
	}
	if work, err := HasWork(okBatch, []byte{1}); err == nil || work {
		t.Fatal("invalid ABI response accepted")
	}
	if len(r.exact) != 0 || len(r.probes) != 0 {
		t.Fatal("malformed batch reached simulator")
	}
}

func TestBatchBoundaryClassifiesExecutionGasFailures(t *testing.T) {
	for _, message := range []string{"out of gas", "Gas required exceeds allowance", "exceeds block gas limit"} {
		cause := errors.New(message)
		err := simulationFailure(t.Context(), errors.Errorf("RPC: %w", cause))
		if !BatchRejected(err) || !errors.Is(err, cause) || err.Error() != "candidate batch is not executable" {
			t.Fatalf("lost boundary or cause: %v", err)
		}
	}
}

func TestSimulationRequiresRPCOverrideSupport(t *testing.T) {
	r, s, call, _ := routeSimulationFixture(t)
	_, err := simulateCallerCalls(t.Context(), r.fakeReader, s.Caller, s.Caller, []ExecutorCall{{s.Executor, call}}, big.NewInt(10), 1000000, nil)
	if err == nil || !strings.Contains(err.Error(), "code-override support") {
		t.Fatal(err)
	}
}

func TestEmbeddedProbeRuntimeMustBePresent(t *testing.T) {
	for _, raw := range []string{"{", `{"runtime":"0x"}`} {
		t.Run(raw, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("missing runtime silently accepted")
				}
			}()
			artifactRuntime([]byte(raw))
		})
	}
}
