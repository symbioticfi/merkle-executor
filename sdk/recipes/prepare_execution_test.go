package recipes

import (
	"bytes"
	"context"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"
)

func TestCompactRuntimeBeforeKeepsCommittedArguments(t *testing.T) {
	tree := singleTree(t)
	leaf := tree.Leaves[0].Hash
	recipe := Recipe{Steps: [][]byte{
		step(Add, pack(t, binaryArgs, input(0), literal(0))),
		manageStep(t, leaf, result(0), nil),
		manageStep(t, leaf, literal(1), nil),
		manageStep(t, leaf, result(0), nil),
	}}
	full, _, err := Assemble(recipe, tree, map[uint]string{0: "17"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	original := bytes.Clone(full)
	data, err := CompactRuntimeBefore(full, 3)
	if err != nil {
		t.Fatal(err)
	}
	want, _, err := Assemble(recipe, tree, map[uint]string{0: "17"}, nil, []uint{1})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want) || !bytes.Equal(full, original) {
		t.Fatal("compaction changed more than the optional runtime slot")
	}
	for _, tc := range []struct {
		name   string
		data   []byte
		before uint
		fail   bool
	}{
		{name: "disabled", data: full},
		{name: "malformed", data: []byte{1}, before: 3, fail: true},
		{name: "already compact", data: data, before: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CompactRuntimeBefore(tc.data, tc.before)
			if got != nil || (err != nil) != tc.fail {
				t.Fatalf("compaction returned %x with error %v", got, err)
			}
		})
	}
}

type compactExecutionReader struct {
	*fakeReader
	compactErr error
	attempts   []bool
}

func (r *compactExecutionReader) CallContract(ctx context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	if !isExecutionCall(call.Data) {
		return r.fakeReader.CallContract(ctx, call, block)
	}
	if call.From != r.caller || call.To == nil || *call.To != r.executor || block == nil || block.Uint64() != r.head || call.Gas != 2_000_000 {
		r.t.Fatal("simulation did not use the authenticated execution context")
	}
	decoded, err := decodeExecution(call.Data)
	if err != nil {
		r.t.Fatal(err)
	}
	if len(decoded.runtime) != 3 || len(decoded.runtime[1]) == 0 || len(decoded.runtime[2]) == 0 {
		r.t.Fatal("compaction changed a slot at or beyond the boundary")
	}
	compact := len(decoded.runtime[0]) == 0
	r.attempts = append(r.attempts, compact)
	// The reader sees a copy of the admitted payload and its destination.
	call.Data[0] ^= 0xff
	*call.To = common.Address{}
	if compact {
		return nil, r.compactErr
	}
	return nil, nil
}

func TestPrepareExecutionCompactsConditionalRuntime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		before     uint
		compactErr error
		replace    bool
		want       []bool
		wantError  bool
	}{
		{name: "compact", before: 2, want: []bool{true}},
		{name: "full on compact revert", before: 2, compactErr: repeatedProbeError{}, want: []bool{true, false}},
		{name: "transport error", before: 2, compactErr: errors.New("RPC unavailable"), want: []bool{true}, wantError: true},
		{name: "keep action replacement", before: 2, replace: true, want: []bool{false}},
		{name: "disabled", want: []bool{false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := singleTree(t)
			leaf := tree.Leaves[0]
			recipe := Recipe{Steps: [][]byte{
				step(Add, pack(t, binaryArgs, input(0), literal(0))),
				manageStep(t, leaf.Hash, result(0), nil),
				manageStep(t, leaf.Hash, literal(1), nil),
				manageStep(t, leaf.Hash, result(0), nil),
			}}
			r := &compactExecutionReader{fakeReader: fakeChain(t, recipe), compactErr: tc.compactErr}
			r.root = tree.Root
			prepared, err := DiscoverBatch(t.Context(), r, []common.Address{r.executor}, []common.Address{r.account}, r.caller, PreparationOptions{})
			if err != nil {
				t.Fatal(err)
			}
			r.head = 11
			var actions map[string]hexutil.Bytes
			if tc.replace {
				actions = map[string]hexutil.Bytes{"1:0": leaf.Data}
			}
			call, err := PrepareExecution(t.Context(), r, prepared[0], tree, r.caller, map[uint]string{0: "0"}, actions,
				ExecutionOptions{CompactBefore: tc.before, MaxGas: 2_000_000})
			if (err != nil) != tc.wantError || !slices.Equal(r.attempts, tc.want) {
				t.Fatalf("simulated compact/full %v, want %v, err=%v", r.attempts, tc.want, err)
			}
			if tc.wantError {
				if len(call.Data) != 0 {
					t.Fatal("returned calldata after failed admission")
				}
				return
			}
			execution, err := decodeExecution(call.Data)
			if err != nil {
				t.Fatal(err)
			}
			if call.Executor != r.executor {
				t.Fatal("simulation mutated the returned destination")
			}
			if compact := len(execution.runtime[0]) == 0; compact != tc.want[len(tc.want)-1] {
				t.Fatal("returned a different variant from the last simulation")
			}
		})
	}
}

func TestPrepareExecutionRejectsInvalidInputsBeforeSimulation(t *testing.T) {
	caller := common.Address{1}
	recipe := Recipe{Steps: [][]byte{step(Add, pack(t, binaryArgs, input(0), literal(0)))}}
	for _, tc := range []struct {
		name   string
		recipe Recipe
		inputs map[uint]string
		sender common.Address
		want   string
	}{
		{name: "malformed recipe", recipe: Recipe{Steps: [][]byte{nil}}, sender: caller, want: "empty instruction"},
		{name: "missing input", recipe: recipe, sender: caller, want: "input 0 is required"},
		{name: "missing sender", recipe: recipe, inputs: map[uint]string{0: "0"}, want: "invalid executor routing identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared := PreparedRecipe{Snapshot: Snapshot{Executor: common.Address{2}, Caller: caller}, Recipe: tc.recipe}
			call, err := PrepareExecution(t.Context(), nil, prepared, nil, tc.sender, tc.inputs, nil, ExecutionOptions{CompactBefore: 1})
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(call.Data) != 0 {
				t.Fatalf("prepare returned %x with error %v, want %q", call.Data, err, tc.want)
			}
		})
	}
}
