package recipes

import (
	"bytes"
	"context"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"
)

// ExecutionOptions controls single-recipe admission. CompactBefore is an
// exclusive step index for trying empty, result-gated Manage slots. Zero keeps
// all runtime payloads. MaxGas uses the prepared-batch admission defaults.
type ExecutionOptions struct {
	CompactBefore uint
	MaxGas        uint64
}

// PrepareExecution assembles, routes and simulates a single committed recipe.
// A compact attempt must succeed with the exact routed calldata. A contract or
// gas rejection of the compact attempt falls back to full runtime data.
func PrepareExecution(ctx context.Context, reader Reader, prepared PreparedRecipe, tree *Tree, sender common.Address, inputs map[uint]string, actions map[string]hexutil.Bytes, options ExecutionOptions) (ExecutorCall, error) {
	attempt := func(skip []uint) (ExecutorCall, error) {
		inner, leaves, err := Assemble(prepared.Recipe, tree, inputs, actions, skip)
		if err != nil {
			return ExecutorCall{}, errors.Errorf("assemble executor call: %w", err)
		}
		snapshot := prepared.Snapshot
		call, err := RouteExecution(ctx, reader, snapshot, sender, inner)
		if err != nil {
			return ExecutorCall{}, errors.Errorf("route executor call: %w", err)
		}
		simulate := func(ctx context.Context, request PreparedBatchSimulationRequest) error {
			to := call.Executor
			_, err := reader.CallContract(ctx, ethereum.CallMsg{
				From: sender, To: &to, Data: bytes.Clone(call.Data), Gas: request.GasLimit,
			}, request.BlockNumber)
			return err
		}
		err = ValidatePreparedBatchWithSimulation(ctx, reader, []PreparedRecipe{prepared},
			[]ExecutorCall{{Executor: snapshot.Executor, Data: inner}}, [][]common.Hash{leaves}, snapshot.Caller, simulate, options.MaxGas)
		if err != nil {
			return ExecutorCall{}, err
		}
		return call, nil
	}
	if options.CompactBefore != 0 {
		inspection, err := Inspect(prepared.Recipe)
		if err != nil {
			return ExecutorCall{}, err
		}
		var skip []uint
		for _, slot := range inspection.Slots {
			if compactable(slot, options.CompactBefore) && !hasActionReplacement(slot, actions) {
				skip = append(skip, slot.StepIndex)
			}
		}
		if len(skip) != 0 {
			call, err := attempt(skip)
			if !BatchRejected(err) || ctx.Err() != nil {
				return call, err
			}
		}
	}
	return attempt(nil)
}

// CompactRuntimeBefore empties result-gated Manage payloads before the given
// step in a single assembled execution. Nil means there is nothing to compact.
// The caller must preserve any externally substituted actions by putting them
// outside the range and simulate the compact call in its final envelope.
func CompactRuntimeBefore(data []byte, before uint) ([]byte, error) {
	if before == 0 {
		return nil, nil
	}
	execution, err := decodeExecution(data)
	if err != nil {
		return nil, err
	}
	changed := false
	for _, slot := range execution.inspection.Slots {
		if compactable(slot, before) && len(execution.runtime[slot.Index]) > 0 {
			execution.runtime[slot.Index] = nil
			changed = true
		}
	}
	if !changed {
		return nil, nil
	}
	return executorABI.TryPackExecute(execution.recipe.Queries, execution.recipe.Steps, execution.inputs, execution.runtime)
}

func compactable(slot RuntimeSlot, before uint) bool {
	return slot.StepIndex < before && slot.Operation == Manage && slot.Gate.Source == Result
}

func hasActionReplacement(slot RuntimeSlot, actions map[string]hexutil.Bytes) bool {
	for i := range slot.Leaves {
		if _, ok := actions[actionKey(slot.StepIndex, i)]; ok {
			return true
		}
	}
	return false
}
