package transaction

import (
	"context"
	"math/big"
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

// deliverBundle records the routing outcome on the manager's lifecycle.
func (m *Manager) deliverBundle(ctx context.Context, txs []*types.Transaction, target BundleTarget, req Request, kind string, private bool) error {
	err := m.cfg.BundleRouter.broadcast(ctx, txs, target, private)
	outcome, reason := "acknowledged", ""
	if err != nil {
		outcome, reason = "unacknowledged", err.Error()
	}
	m.log.Info("transaction bundle delivery", "solver", req.Solver, "label", req.Label, "kind", kind,
		"hash", txs[0].Hash().Hex(), "transactions", len(txs), "targetBlock", target.BlockNumber,
		"outcome", outcome, "reason", reason)
	return err
}

// expireStrictBundle settles the remaining tickets only when every outstanding
// delivery window has closed and the account still owns the first unused nonce.
func (m *Manager) expireStrictBundle(ctx context.Context) bool {
	if m.cfg.BundleRouter == nil || m.pending == nil {
		return false
	}
	w := m.current
	if w == nil && len(m.group) != 0 {
		w = m.pending.attempts[0].work
	}
	if w == nil || !w.strict || w.finished || w.req.Deadline.IsZero() || time.Now().Before(w.req.Deadline) {
		return false
	}

	nonces := append([]*pendingNonce{m.pending}, m.future...)
	var lastBlock uint64
	for _, p := range nonces {
		if p.resolved || p.private || p.maxBundleBlock == 0 {
			return false
		}
		lastBlock = max(lastBlock, p.maxBundleBlock)
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	head, err := m.latestDeliveryHead(ctx)
	if err != nil || head <= lastBlock || head-lastBlock < m.cfg.Confirmations {
		return false
	}
	block := new(big.Int).SetUint64(head - m.cfg.Confirmations)
	witness, err := m.backend.HeaderByNumber(ctx, block)
	if err != nil || witness == nil || witness.Number == nil || witness.Number.Cmp(block) != 0 {
		return false
	}
	mined, err := m.backend.NonceAt(ctx, m.signer.Address(), block)
	if err != nil || mined != m.pending.nonce {
		return false
	}
	// Retain ownership if a transaction is visible past its bundle window.
	if err := m.checkPendingNonce(ctx, mined); err != nil {
		return false
	}
	stable, err := m.backend.HeaderByNumber(ctx, block)
	if err != nil || stable == nil || stable.Hash() != witness.Hash() {
		return false
	}

	// Keep the attempts on each result for diagnostics. They can no longer
	// land in a target block, so new work may reuse these nonce slots.
	for _, p := range nonces {
		p.resolved = true
	}
	m.advanceResolvedNonces()
	for _, p := range nonces {
		for _, a := range p.attempts {
			m.finish(a.work, ErrBundleExpired, nil)
		}
	}
	return true
}
