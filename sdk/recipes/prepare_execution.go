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
			if slot.StepIndex >= options.CompactBefore || slot.Operation != Manage || slot.Gate.Source != Result {
				continue
			}
			if !hasActionReplacement(slot, actions) {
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

func hasActionReplacement(slot RuntimeSlot, actions map[string]hexutil.Bytes) bool {
	for i := range slot.Leaves {
		if _, ok := actions[actionKey(slot.StepIndex, i)]; ok {
			return true
		}
	}
	return false
}
