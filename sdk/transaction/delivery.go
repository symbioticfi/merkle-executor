package transaction

import (
	"context"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
)

// BundleTarget bounds private delivery to one block and its eligible timestamps.
// A zero block number uses the next signed-head block when a BundleRouter is configured.
type BundleTarget struct {
	BlockNumber uint64
	Earliest    time.Time
	Latest      time.Time
}

// BundleBroadcaster delivers the already signed transaction to configured builders.
type BundleBroadcaster func(context.Context, *types.Transaction, BundleTarget) error

// BundleGroupBroadcaster delivers ordered signed transactions in one block bundle.
type BundleGroupBroadcaster func(context.Context, []*types.Transaction, BundleTarget) error

func (send BundleGroupBroadcaster) Single() BundleBroadcaster {
	if send == nil {
		return nil
	}
	return func(ctx context.Context, tx *types.Transaction, target BundleTarget) error {
		return send(ctx, []*types.Transaction{tx}, target)
	}
}

type accessListOptimizer interface {
	// OptimizedAccessList returns a list only when simulation preserves execution and saves gas.
	OptimizedAccessList(context.Context, ethereum.CallMsg, *types.Header) types.AccessList
}

type gasEstimate struct {
	gas  uint64
	list types.AccessList
}

func (m *Manager) estimateGas(ctx context.Context, req Request, msg ethereum.CallMsg, head *types.Header) (uint64, types.AccessList, error) {
	optimizer, ok := m.backend.(accessListOptimizer)
	if !req.OptimizeAccessList || !ok {
		gas, err := m.backend.EstimateGas(ctx, msg)
		return gas, nil, err
	}

	probe, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	optimized := make(chan gasEstimate, 1)
	go func(msg ethereum.CallMsg) {
		msg.AccessList = optimizer.OptimizedAccessList(probe, msg, head)
		if len(msg.AccessList) > 0 {
			if gas, err := m.backend.EstimateGas(probe, msg); err == nil && gas > 0 {
				optimized <- gasEstimate{gas: gas, list: msg.AccessList}
				return
			}
		}
		optimized <- gasEstimate{}
	}(msg)
	gas, err := m.backend.EstimateGas(ctx, msg)
	if err != nil {
		return 0, nil, err
	}
	select {
	case result := <-optimized:
		if result.gas > 0 && result.gas < gas {
			return result.gas, result.list, nil
		}
	case <-probe.Done():
	}
	return gas, nil, nil
}

func (m *Manager) warmBundleRoutes(ctx context.Context) {
	if m.cfg.BundleRouter != nil {
		m.cfg.BundleRouter.Warm(ctx)
	}
}

func (m *Manager) automaticBundleTarget(ctx context.Context, head uint64, deadline time.Time) BundleTarget {
	if m.cfg.BundleRouter == nil || head+1 == 0 {
		return BundleTarget{}
	}
	cutoff := time.Now().Add(15 * time.Second)
	if end, ok := ctx.Deadline(); ok {
		cutoff = minTime(cutoff, end)
	}
	if !deadline.IsZero() {
		cutoff = minTime(cutoff, deadline)
	}
	return BundleTarget{BlockNumber: head + 1, Latest: cutoff}
}

func (m *Manager) latestDeliveryHead(ctx context.Context) (uint64, error) {
	header, err := m.backend.HeaderByNumber(ctx, nil)
	if err != nil {
		return 0, protocolio.Failure("read delivery head", err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64()+1 == 0 {
		return 0, errors.New("invalid delivery head")
	}
	return header.Number.Uint64(), nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
