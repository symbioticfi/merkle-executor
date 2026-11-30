package transaction

import (
	"context"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
)

// BundleTarget bounds extra private delivery to one block and its eligible timestamps.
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

func (m *Manager) bundleGroupBroadcaster() BundleGroupBroadcaster {
	if m.cfg.BundleRouter != nil {
		return m.cfg.BundleRouter.Broadcast
	}
	return m.cfg.BroadcastBundleGroup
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

func withRelay(ctx context.Context, target BundleTarget, primary, relay func(context.Context) error) error {
	deadline := time.Now().Add(5 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	results := make(chan error, 2)
	// Acknowledgment on one path must not interrupt delivery on the other.
	// The original signing cutoff still bounds both attempts.
	go func() {
		send, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
		defer cancel()
		results <- primary(send)
	}()
	go func() {
		send, cancel := context.WithDeadline(context.WithoutCancel(ctx), minTime(deadline, target.Latest))
		defer cancel()
		results <- relay(send)
	}()
	for range 2 {
		select {
		case err := <-results:
			if err == nil {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// An attempt may have been accepted before the connection failed.
	return errors.New("broadcast acknowledgment unavailable; ownership retained")
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
