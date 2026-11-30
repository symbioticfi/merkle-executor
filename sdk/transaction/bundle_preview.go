package transaction

import (
	"context"
	"crypto/rand"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
)

// BundlePreviewOptions restricts which builders can receive an early bundle.
type BundlePreviewOptions struct {
	// MaxBlockNumber opts into Debuilder's range. An exact timestamp still
	// applies to all eligible heights. Zero uses the target block alone.
	MaxBlockNumber uint64
}

// BundlePreview tracks the replacement identity for an exact mainnet slot.
type BundlePreview struct {
	router    *BundleRouter
	target    BundleTarget
	lastBlock uint64
	seed      [32]byte
	raw       []string
	signers   []common.Address
	nonces    []uint64

	mu        sync.Mutex
	finalized []string
}

// StagePreview sends a bundle early to builders supporting exact timestamps
// and ordered replacements. The caller must own its nonces and permit the
// preview to execute in the target slot. A partially acknowledged submission
// returns its handle so the caller can still finalize or withdraw it.
func (r *BundleRouter) StagePreview(ctx context.Context, txs []*types.Transaction, target BundleTarget, opts BundlePreviewOptions) (*BundlePreview, error) {
	const genesis, slotSeconds = 1606824023, 12
	second := target.Latest.Unix()
	if r.chainID != 1 || target.BlockNumber == 0 || !target.Latest.Equal(target.Earliest) ||
		target.Latest.Nanosecond() != 0 || !time.Now().Before(target.Latest) || (second-genesis)%slotSeconds != 0 {
		return nil, errors.New("bundle preview requires an exact future Ethereum mainnet slot")
	}
	if last := opts.MaxBlockNumber; last != 0 && (last < target.BlockNumber || last-target.BlockNumber > 2) {
		return nil, errors.New("invalid Debuilder block range")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := r.rawTransactions(txs)
	if err != nil {
		return nil, err
	}
	p := &BundlePreview{
		router: r, target: target, lastBlock: opts.MaxBlockNumber,
		raw: raw, signers: make([]common.Address, len(txs)), nonces: make([]uint64, len(txs)),
	}
	if _, err := rand.Read(p.seed[:]); err != nil {
		return nil, errors.Errorf("generate bundle replacement identity: %w", err)
	}
	for i, tx := range txs {
		sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
		if err != nil {
			return nil, errors.Errorf("recover bundle transaction sender: %w", err)
		}
		p.signers[i], p.nonces[i] = sender, tx.Nonce()
	}
	submissions := r.submissions(raw, target, bundlePreview, p.seed, p.lastBlock)
	if len(submissions) == 0 {
		return nil, errors.New("no route supports the requested bundle preview")
	}
	return p, r.dispatch(ctx, target, submissions, false)
}

// Finalize replaces the preview with signed transactions for the same nonces
// and senders. Retry calls must supply the same final bytes.
func (p *BundlePreview) Finalize(ctx context.Context, txs []*types.Transaction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(txs) != len(p.nonces) {
		return errors.New("bundle replacement must retain preview nonces")
	}
	raw, err := p.router.rawTransactions(txs)
	if err != nil {
		return err
	}
	for i, tx := range txs {
		sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
		if err != nil || sender != p.signers[i] || tx.Nonce() != p.nonces[i] {
			return errors.New("bundle replacement must retain preview senders and nonces")
		}
	}

	p.mu.Lock()
	if p.finalized != nil && !slices.Equal(raw, p.finalized) {
		p.mu.Unlock()
		return errors.New("bundle replacement bytes already selected")
	}
	p.finalized = raw
	p.mu.Unlock()
	submissions := p.router.submissions(raw, p.target, bundleFinal, p.seed, p.lastBlock)
	return p.router.dispatch(ctx, p.target, submissions, true)
}

// Withdraw supersedes a preview that has yet to be sealed. Its acknowledgments
// do not release nonces. The caller must continue tracking canonical inclusion.
func (p *BundlePreview) Withdraw(ctx context.Context) error {
	p.mu.Lock()
	finalized := p.finalized != nil
	p.mu.Unlock()
	if finalized {
		return errors.New("bundle finalization already started")
	}
	submissions := p.router.submissions(p.raw, p.target, bundleWithdraw, p.seed, p.lastBlock)
	return p.router.dispatch(ctx, p.target, submissions, true)
}
