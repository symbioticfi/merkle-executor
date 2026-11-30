package transaction

import (
	"context"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"golang.org/x/sync/errgroup"
)

const maxSameBlockTransactions = 16

func (m *Manager) initialGroup(ctx context.Context, first *work) {
	members := append([]*work{first}, first.following...)
	first.following = nil
	ctx, cancel := context.WithDeadline(ctx, first.initialDeadline)
	defer cancel()
	m.warmBundleRoutes(ctx)
	m.observe(ctx)
	if m.pending != nil {
		// An earlier signed nonce may still be live. Use the existing replacement
		// rules for the head and leave the other requests eligible for a new window.
		for _, w := range members[1:] {
			w.results <- Result{Err: ErrBusy, NotAdmitted: true}
			w.readyOnce.Do(func() { close(w.ready) })
		}
		m.current = first
		m.Metrics.begin(first.req)
		m.initial(ctx, first)
		return
	}

	m.group, m.groupRemaining = members, len(members)
	for _, w := range members {
		w.inGroup = true
		m.Metrics.begin(w.req)
	}
	defer func() {
		for _, w := range members {
			w.initialContext = nil
		}
	}()
	txs, err := m.prepareGroup(ctx, members)
	if err != nil {
		for _, w := range members {
			m.finish(w, err, nil)
		}
		return
	}

	nonces := make([]*pendingNonce, len(txs))
	for i, tx := range txs {
		// Retain each allowable fee floor even if one route times out. A relay
		// can accept every transaction without returning an acknowledgment.
		p := &pendingNonce{nonce: tx.Nonce(), accepted: fees{tip: tx.GasTipCap(), cap: tx.GasFeeCap()}}
		m.captureNonce(p, members[i], tx)
		nonces[i] = p
	}
	m.pending, m.future = nonces[0], nonces[1:]
	m.mu.Lock()
	m.floor = m.pending.accepted
	m.mu.Unlock()
	err = m.broadcastGroup(ctx, members, txs)
	for _, p := range nonces {
		p.lastReplacement, p.lastBroadcast = time.Now(), time.Now()
		p.retryBroadcast = err != nil
	}
}

func (m *Manager) prepareGroup(ctx context.Context, members []*work) ([]*types.Transaction, error) {
	if m.cfg.BundleRouter != nil {
		target := members[0].req.Bundle
		for _, w := range members[1:] {
			if !sameBundleTarget(w.req.Bundle, target) {
				return nil, errors.New("transaction group requires a shared bundle target")
			}
		}
	}
	first, err := m.groupNonce(ctx)
	if err != nil {
		return nil, err
	}
	if first < m.nonceFloor || math.MaxUint64-first < uint64(len(members)) {
		return nil, errors.New("inconsistent sending nonce for transaction group")
	}

	txs := make([]*types.Transaction, len(members))
	pricing, read := errgroup.WithContext(ctx)
	for i, w := range members {
		pricing.Go(func() error {
			tx, head, err := m.buildUnsigned(read, w, first+uint64(i), fees{})
			txs[i] = tx
			w.signedHead = head
			return err
		})
	}
	if err := pricing.Wait(); err != nil {
		return nil, err
	}
	cost := new(big.Int)
	for _, tx := range txs {
		cost.Add(cost, tx.Cost())
	}
	if err := m.checkCost(ctx, cost); err != nil {
		return nil, err
	}
	fresh, err := m.groupNonce(ctx)
	if err != nil {
		return nil, err
	}
	if fresh != first {
		return nil, ErrNonceConsumed
	}
	for i, w := range members {
		if err := m.invalid(ctx, w); err != nil {
			return nil, err
		}
		txs[i], err = m.signPrepared(ctx, w, txs[i])
		if err != nil {
			return nil, err
		}
	}
	return txs, ctx.Err()
}

func (m *Manager) groupNonce(ctx context.Context) (uint64, error) {
	mined, err := m.backend.NonceAt(ctx, m.signer.Address(), nil)
	if err != nil {
		return 0, protocolio.Failure("read mined nonce for transaction group", err)
	}
	pending, err := m.backend.PendingNonceAt(ctx, m.signer.Address())
	if err != nil {
		return 0, protocolio.Failure("read pending nonce for transaction group", err)
	}
	if pending != mined {
		return 0, errors.New("signer has unknown pending work")
	}
	return mined, nil
}

func (m *Manager) broadcastGroup(ctx context.Context, members []*work, txs []*types.Transaction) error {
	if m.cfg.BundleRouter == nil {
		var last error
		for i, tx := range txs {
			if err := m.broadcast(ctx, tx, members[i].req, "group", false); err != nil {
				m.report(members[i], err)
				last = err
			}
		}
		return last
	}
	target := members[0].req.Bundle
	if target.BlockNumber == 0 {
		head := members[0].signedHead
		for _, w := range members[1:] {
			head = max(head, w.signedHead)
		}
		target = m.automaticBundleTarget(ctx, head, time.Time{})
	}
	err := m.cfg.BundleRouter.Broadcast(ctx, txs, target)
	for _, w := range members {
		w.owned.lastBundleBlock = target.BlockNumber
		m.Metrics.broadcast(w.req, "group", err)
		if err != nil {
			m.report(w, err)
		}
	}
	return err
}

func sameBundleTarget(a, b BundleTarget) bool {
	return a.BlockNumber == b.BlockNumber && a.Earliest.Equal(b.Earliest) && a.Latest.Equal(b.Latest)
}

func (m *Manager) rebroadcastBundleGroup(ctx context.Context, head *work, tx *types.Transaction, target BundleTarget, kind string) error {
	txs := []*types.Transaction{tx}
	for _, pending := range m.future {
		if pending.resolved || pending.nonce != tx.Nonce()+uint64(len(txs)) {
			break
		}
		a := pending.attempts[len(pending.attempts)-1]
		if a.work.finished || !sameBundleTarget(a.work.req.Bundle, head.req.Bundle) || m.invalid(ctx, a.work) != nil {
			break
		}
		if limit := a.work.req.Deadline; !limit.IsZero() {
			target.Latest = minTime(target.Latest, limit)
		}
		txs = append(txs, a.tx)
		pending.lastBundleBlock = target.BlockNumber
	}
	err := m.cfg.BundleRouter.Broadcast(ctx, txs, target)
	m.Metrics.broadcast(head.req, kind, err)
	return err
}
