package keeper

import (
	"bytes"
	"context"
	"math/big"
	"slices"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	executor "github.com/symbioticfi/merkle-executor/sdk/bindings/recipeexecutor"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

type envelopeReader struct {
	*plannerScaleReader
	simulate func(ethereum.CallMsg) error
}

func (r envelopeReader) CallContract(ctx context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	if msg.Gas != 0 {
		if err := r.simulate(msg); err != nil {
			return nil, err
		}
	}
	return r.plannerScaleReader.CallContract(ctx, msg, block)
}

func TestPlannerAdmitsOnlyTheSimulatedCompaction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		calls int
	}{
		{name: "compact succeeds", calls: 1},
		{name: "compact reverts", err: errors.New("out of gas"), calls: 2},
		{name: "compact RPC fails", err: errors.New("connection lost"), calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, _, batch := scaleFixture(t, 1)
			member := &r.members[0]
			call := member.Recipe.Steps[0]
			zero, err := scaleArgs(t, "uint256", "uint256").Pack(new(big.Int), new(big.Int))
			if err != nil {
				t.Fatal(err)
			}
			gate := new(big.Int).Lsh(big.NewInt(int64(recipes.Result)), 216)
			args, err := scaleArgs(t, "uint256", "bytes32[]", "uint256[][]").Pack(gate, []common.Hash{{1}}, [][]*big.Int{{}})
			if err != nil {
				t.Fatal(err)
			}
			member.Recipe.Steps = [][]byte{append([]byte{recipes.Add}, zero...), append([]byte{recipes.Manage}, args...), call}
			member.Snapshot.RecipeHash, err = recipes.HashRecipe(member.Recipe)
			if err != nil {
				t.Fatal(err)
			}
			plan := &batch.Members[0].Plan
			batch.To = plan.Snapshot.Executor
			plan.Outputs = [][]provider.Output{{{CompactBefore: 2}}}
			binding := executor.NewRecipeExecutor()
			full := binding.PackExecute(nil, member.Recipe.Steps, nil, [][]byte{{1, 2, 3}})
			compact := binding.PackExecute(nil, member.Recipe.Steps, nil, [][]byte{nil})
			plan.Calldata = full
			var calls [][]byte
			p.Chain = envelopeReader{plannerScaleReader: r, simulate: func(msg ethereum.CallMsg) error {
				calls = append(calls, bytes.Clone(msg.Data))
				if bytes.Equal(msg.Data, compact) {
					return tc.err
				}
				return nil
			}}
			err = p.validateExecution(t.Context(), &batch, r.members)
			wantCalls := [][]byte{compact, full}[:tc.calls]
			if !slices.EqualFunc(calls, wantCalls, bytes.Equal) {
				t.Fatalf("expected %d simulations in compact then full order, got %d (error %v)", tc.calls, len(calls), err)
			}
			if tc.err != nil && tc.calls == 1 {
				if err == nil || !bytes.Equal(plan.Calldata, full) {
					t.Fatalf("transport failure admitted a plan: %v", err)
				}
				return
			}
			_, submitted, txErr := batch.Transaction()
			if err != nil || txErr != nil || !bytes.Equal(submitted, wantCalls[len(wantCalls)-1]) {
				t.Fatalf("transaction differs from admitted payload: validation=%v transaction=%v", err, txErr)
			}
		})
	}
}

func TestPlannerRejectsMalformedCompactionBeforeSimulation(t *testing.T) {
	p, r, _, batch := scaleFixture(t, 1)
	p.Chain = nil
	plan := &batch.Members[0].Plan
	plan.Outputs = [][]provider.Output{{{CompactBefore: 1}}}
	plan.Calldata = []byte{1}
	if err := p.validateExecution(t.Context(), &batch, r.members); err == nil || !bytes.Equal(plan.Calldata, []byte{1}) {
		t.Fatalf("malformed execution changed or reached validation: %x, %v", plan.Calldata, err)
	}
}

func TestPlannerFitShrinksEnvelopesToConfiguredGasBudget(t *testing.T) {
	for _, kind := range []string{"same executor", "delegated"} {
		t.Run(kind, func(t *testing.T) {
			count := 4
			if kind == "same executor" {
				count = 1
			}
			p, r, strategies, batch := scaleFixture(t, count)
			p.MaxGas = 2_000_000
			r.accepted = map[int]bool{1: true, 2: true, 3: true, 4: true}
			r.gasPerCall = 1_000_000
			if kind == "same executor" {
				entry := batch.Members[0].Plan.Calldata
				var err error
				batch.Members[0].Plan.Calldata, err = recipes.Multicall([][]byte{entry, entry, entry, entry})
				if err != nil {
					t.Fatal(err)
				}
			}
			hash := r.header.Hash()
			plan, err := p.fit(t.Context(), batch, r.members, strategies, nil)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "same executor" {
				entries, err := recipes.Executions(plan.Members[0].Plan.Calldata)
				if err != nil || len(entries) != 2 {
					t.Fatalf("fit retained %d executions: %v", len(entries), err)
				}
			} else if len(plan.Members) != 2 {
				t.Fatalf("fit retained %d executors", len(plan.Members))
			}
			if len(r.gasBudgets) == 0 {
				t.Fatal("missing exact envelope simulation")
			}
			for _, gas := range r.gasBudgets {
				if gas != 2_000_000 {
					t.Fatalf("fit simulated gas %d outside configured budget", gas)
				}
			}
			if r.header.Hash() != hash {
				t.Fatal("gas budgeting changed the canonical header")
			}
		})
	}
}

func TestPlannerDirectAdmissionUsesConfiguredGasBudget(t *testing.T) {
	p, r, strategies, _ := scaleFixture(t, 1)
	p.Chain = struct{ Backend }{r}
	p.MaxGas = 2_000_000
	if _, err := p.PrepareExecution(t.Context(), strategies); err != nil {
		t.Fatal(err)
	}
	if len(r.gasBudgets) != 1 || r.gasBudgets[0] != 2_000_000 {
		t.Fatalf("direct admission budgets: %v", r.gasBudgets)
	}
}

func TestPlannerRepetitionUsesConfiguredGasBudget(t *testing.T) {
	p, r, strategies, _ := scaleFixture(t, 1)
	p.MaxGas = 2_000_000
	r.accepted = map[int]bool{1: true, 2: true}
	if _, err := p.PrepareExecution(t.Context(), strategies); err != nil {
		t.Fatal(err)
	}
	if len(r.gasBudgets) < 3 {
		t.Fatalf("missing repetition simulations: %v", r.gasBudgets)
	}
	for _, gas := range r.gasBudgets {
		if gas != 2_000_000 {
			t.Fatalf("repetition simulated gas %d outside configured budget", gas)
		}
	}
}
