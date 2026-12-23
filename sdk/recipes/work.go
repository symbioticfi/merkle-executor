package recipes

import (
	"math/big"

	"github.com/go-errors/errors"
)

type executionWork uint8

const (
	noWork executionWork = iota
	approvalWork
	actionWork
)

// HasWork classifies the results of a successful full original execute call.
// It does not simulate execution or prove success itself. Manage is conditional
// on its committed gate; Call and Approve are unconditional, including zero
// approvals and calls with zero-valued arguments. Every instruction and the
// complete result vector are checked before returning a work decision.
func HasWork(calldata, returned []byte) (bool, error) {
	return hasWork(calldata, returned, 0)
}

// hasWork with a positive minimum ignores approvals and any Manage whose
// result gate is below it. The minimum only has meaning for recipes that gate
// each move on its amount.
func hasWork(calldata, returned []byte, minimum uint64) (bool, error) {
	calls, results, err := executionResults(calldata, returned)
	if err != nil {
		return false, err
	}
	work := false
	for i, call := range calls {
		decoded, err := decodeExecution(call)
		if err != nil {
			return false, err
		}
		decoded.minimum = minimum
		active, err := decoded.work(results[i])
		if err != nil {
			return false, err
		}
		work = work || active != noWork
	}
	return work, nil
}

func (e execution) work(returned []byte) (executionWork, error) {
	recipe, inputs := e.recipe, e.inputs
	values, err := stepResults(returned, len(recipe.Steps))
	if err != nil {
		return noWork, err
	}
	required := e.inspection.Inputs
	missingInputs := len(required) > 0 && required[len(required)-1] >= uint(len(inputs))
	var skipped map[uint]bool
	if missingInputs {
		skipped = make(map[uint]bool)
	}
	work := noWork
	minimum := new(big.Int).SetUint64(e.minimum)
	for _, slot := range e.inspection.Slots {
		if slot.Operation == Approve {
			if e.minimum == 0 {
				work = max(work, approvalWork)
			}
			continue
		}
		gate := slot.Gate.Value
		switch slot.Gate.Source {
		case Input:
			if slot.Gate.Value.Uint64() >= uint64(len(inputs)) {
				return noWork, errors.New("execution gate input out of bounds")
			}
			gate = inputs[slot.Gate.Value.Uint64()]
		case Result:
			gate = values[slot.Gate.Value.Uint64()]
		}
		if gate.Sign() == 0 {
			if missingInputs {
				skipped[slot.StepIndex] = true
			}
		} else if len(slot.Leaves) != 0 && (slot.Gate.Source != Result || gate.Cmp(minimum) >= 0) {
			work = actionWork
		}
	}
	// Only bindings inside a zero-gated Manage may refer to omitted inputs.
	if missingInputs {
		_, required, err := inspect(recipe, skipped)
		if err != nil {
			return noWork, err
		}
		if len(required) > 0 && required[len(required)-1] >= uint(len(inputs)) {
			return noWork, errors.New("execution input out of bounds")
		}
	}
	for _, step := range recipe.Steps {
		if step[0] == Call {
			return actionWork, nil
		}
	}
	return work, nil
}
