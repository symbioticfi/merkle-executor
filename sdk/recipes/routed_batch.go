package recipes

import (
	"bytes"
	"context"
	"math/big"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
)

// RoutedExecution identifies an authorized execution and its outer route.
type RoutedExecution struct {
	Call                 ExecutorCall
	ThroughAccessManager bool
}

// BatchRoutedExecutions composes calls to the same executor or AccessManager
// and simulates the combined transaction from its actual signer. Callers prepare
// and validate each member before offering it for batching.
func BatchRoutedExecutions(ctx context.Context, reader Reader, calls []RoutedExecution, sender common.Address, block *big.Int, gas uint64) (ExecutorCall, error) {
	if len(calls) == 0 {
		return ExecutorCall{}, errors.New("missing routed executions")
	}
	first := calls[0]
	if len(calls) == 1 {
		return first.Call, nil
	}
	entries := make([][]byte, 0, len(calls))
	for _, member := range calls {
		if member.Call.Executor != first.Call.Executor || member.ThroughAccessManager != first.ThroughAccessManager {
			return ExecutorCall{}, errors.New("different execution routes")
		}
		entries = append(entries, member.Call.Data)
	}
	var data []byte
	var err error
	if first.ThroughAccessManager {
		manager := accessmanager.NewAccessManager()
		selector := manager.GetABI().Methods["execute"].ID
		for _, entry := range entries {
			if !bytes.HasPrefix(entry, selector) {
				return ExecutorCall{}, errors.New("AccessManager batch contains a non-execute call")
			}
		}
		data, err = manager.TryPackMulticall(entries)
	} else {
		data, err = Multicall(entries)
	}
	if err != nil {
		return ExecutorCall{}, err
	}
	to := first.Call.Executor
	if _, err := reader.CallContract(ctx, ethereum.CallMsg{From: sender, To: &to, Data: data, Gas: gas}, block); err != nil {
		return ExecutorCall{}, errors.Errorf("simulate routed batch: %w", err)
	}
	return ExecutorCall{Executor: to, Data: data}, nil
}
