// Package transaction owns one process-local signer and its unresolved nonces.
// Hosts own order and claim discovery and explicitly start the transaction worker.
package transaction

import (
	"bytes"
	"context"
	"math"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/go-errors/errors"
	"github.com/go-logr/logr"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/signer"
)

// Backend uses the sending endpoint for nonce, funding and submission methods.
type Backend interface {
	NonceAt(context.Context, common.Address, *big.Int) (uint64, error)
	PendingNonceAt(context.Context, common.Address) (uint64, error)
	TransactionSenderBalanceAt(context.Context, common.Address, *big.Int) (*big.Int, error)
	FeeHistory(context.Context, uint64, *big.Int, []float64) (*ethereum.FeeHistory, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	HeaderByHash(context.Context, common.Hash) (*types.Header, error)
	EstimateGas(context.Context, ethereum.CallMsg) (uint64, error)
	SendTransaction(context.Context, *types.Transaction) error
	TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error)
}

const DefaultMaxGas = params.MaxTxGas
const maxAttempts = 256 // Fail closed rather than evict any signed identity at an unresolved nonce.

type Config struct {
	MaxFeeGwei          float64
	MaxGas              uint64
	Confirmations       uint64
	PollInterval        time.Duration
	ReplacementInterval time.Duration
	ShutdownTimeout     time.Duration
	BundleRouter        *BundleRouter
}

// FeeHistoryPolicy selects the lower median reward over the requested blocks.
// A zero BlockCount uses the manager's default policy.
type FeeHistoryPolicy struct {
	BlockCount        uint64
	RewardPercentile  float64
	MaxPriorityFeeWei uint64
	MinPriorityFeeWei uint64
}

type Request struct {
	To                 common.Address
	Data               []byte
	Deadline           time.Time
	MaxFeePerGas       *big.Int
	FeeHistoryPolicy   FeeHistoryPolicy
	OptimizeAccessList bool
	Bundle             BundleTarget
	// ConfirmAtInclusion proves canonical inclusion without waiting for a descendant.
	ConfirmAtInclusion bool
	// Obsolete reports business invalidity; errors preserve the signed lifecycle.
	Obsolete func(context.Context) (bool, error)
	Label    string
	Solver   string
}

type Result struct {
	Hash        common.Hash
	Attempts    []common.Hash
	Receipt     *types.Receipt // Present only after canonical confirmation, including reverts.
	Err         error
	NotAdmitted bool
}

func (r Result) Included() bool { return r.Receipt != nil }
func (r Result) Reverted() bool {
	return r.Receipt != nil && r.Receipt.Status == types.ReceiptStatusFailed
}
func (r Result) Uncertain() bool {
	return !r.Included() && !errors.Is(r.Err, ErrBundleExpired) && (r.Hash != (common.Hash{}) || len(r.Attempts) != 0)
}

var (
	// ErrBundleExpired means the bundle windows closed with the nonce still unused.
	ErrBundleExpired   = errors.New("transaction bundle expired without inclusion")
	ErrBusy            = errors.New("transaction already active")
	ErrNonceConsumed   = errors.New("transaction nonce consumed without this request's receipt")
	ErrRequestObsolete = errors.New("transaction request is obsolete")
	ErrFeeLimitReached = errors.New("transaction fee ceiling reached")
	ErrStopped         = errors.New("transaction manager stopped")
)

type work struct {
	req             Request
	strict          bool
	initialDeadline time.Time
	initialContext  context.Context
	ready           chan struct{}
	results         chan Result
	errors          chan error
	signed          bool // Published by closing ready; only the worker writes it.
	signedHead      uint64
	finished        bool
	following       []*work // Set by the caller before handoff, consumed by the worker.
	owned           *pendingNonce
}

type attempt struct {
	tx   *types.Transaction
	work *work
}
type fees struct{ tip, cap *big.Int }
type pendingNonce struct {
	nonce            uint64
	attempts         []attempt
	accepted         fees
	lastReplacement  time.Time
	lastBroadcast    time.Time
	lastBundleBlock  uint64
	maxBundleBlock   uint64
	private          bool
	retryBroadcast   bool
	receiptCursor    int
	observedAttempts int
	prioritizedLast  bool
	resolved         bool
}

func (p *pendingNonce) recordBundleBlock(block uint64) {
	p.lastBundleBlock = block
	p.maxBundleBlock = max(p.maxBundleBlock, block)
}

// Manager has one unbuffered transaction handoff; domain backlogs stay in the solver.
// The worker alone changes pending nonces and their signed attempts.
type Manager struct {
	// Metrics is configured by the host before Initialize and Start.
	Metrics                   *Metrics
	backend                   Backend
	signer                    signer.Signer
	chainID, feeLimit         *big.Int
	cfg                       Config
	log                       logr.Logger
	queue                     chan *work
	slot                      chan struct{}
	stopping                  chan struct{}
	initialized, strict, full atomic.Bool
	demand                    atomic.Int64
	mu                        sync.Mutex
	started                   bool
	floor                     fees // A detached pricing snapshot for concurrent profitability reads.
	pending                   *pendingNonce
	future                    []*pendingNonce // Signed higher nonces in order.
	group                     []*work
	current                   *work
	nonceFloor                uint64
}

// FeeLimitWei returns the fee ceiling applied by the sender after conversion from gwei.
func (cfg Config) FeeLimitWei() (*big.Int, error) {
	if cfg.MaxFeeGwei < 0 || math.IsNaN(cfg.MaxFeeGwei) || math.IsInf(cfg.MaxFeeGwei, 0) {
		return nil, errors.New("finite nonnegative maxFeeGwei required")
	}
	limit, _ := new(big.Float).Mul(big.NewFloat(cfg.MaxFeeGwei), big.NewFloat(1_000_000_000)).Int(nil)
	if !uint256(limit) || cfg.MaxFeeGwei != 0 && limit.Sign() == 0 {
		return nil, errors.New("maxFeeGwei is outside the transaction fee range")
	}
	return limit, nil
}

// New validates local configuration only. Initialize and Start are explicit host actions.
func New(backend Backend, s signer.Signer, chainID *big.Int, cfg Config, log logr.Logger) (*Manager, error) {
	if backend == nil || s == nil || s.Address() == (common.Address{}) || chainID == nil || chainID.Sign() <= 0 || chainID.BitLen() > 256 || cfg.Confirmations > 1024 {
		return nil, errors.New("backend, signer, positive chain ID and bounded confirmations required")
	}
	limit, err := cfg.FeeLimitWei()
	if err != nil {
		return nil, err
	}
	if cfg.MaxGas == 0 {
		cfg.MaxGas = DefaultMaxGas
	}
	if cfg.PollInterval < 0 || cfg.ReplacementInterval < 0 || cfg.ShutdownTimeout < 0 {
		return nil, errors.New("transaction durations must not be negative")
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 2 * time.Second
	}
	if cfg.ReplacementInterval == 0 {
		cfg.ReplacementInterval = 30 * time.Second
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = time.Minute
	}
	return &Manager{backend: backend, signer: s, chainID: new(big.Int).Set(chainID), feeLimit: limit, cfg: cfg, log: log.WithName("transaction"), queue: make(chan *work), slot: make(chan struct{}, 1), stopping: make(chan struct{})}, nil
}

func (m *Manager) Initialize(ctx context.Context) error {
	if m.feeLimit.Sign() == 0 {
		return ErrFeeLimitReached
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := m.backend.NonceAt(ctx, m.signer.Address(), nil)
	if err != nil {
		return protocolio.Failure("initialize sending nonce", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.initialized.Store(true)
	return nil
}
func (m *Manager) Confirmations() uint64 { return m.cfg.Confirmations }

// Ready reports lifecycle readiness independently of pending transaction admission.
func (m *Manager) Ready() bool {
	select {
	case <-m.stopping:
		return false
	default:
	}
	return m.initialized.Load()
}
func (m *Manager) Available() bool { return m.Ready() && !m.strict.Load() && !m.full.Load() }
func (m *Manager) LaneReady() bool { return m.Available() && m.demand.Load() == 0 }

// Send waits for the actual admitted outcome; cancellation after admission cannot report "not sent".
func (m *Manager) Send(ctx context.Context, req Request) Result {
	result, accepted := m.SendAsync(ctx, req)
	if !accepted {
		return Result{Err: ctx.Err(), NotAdmitted: true}
	}
	return <-result
}
func (m *Manager) SendAsync(ctx context.Context, req Request) (<-chan Result, bool) {
	w, accepted := m.admit(ctx, req, false)
	if !accepted {
		return nil, false
	}
	return w.results, true
}
func newWork(ctx context.Context, req Request, strict bool) *work {
	req.Data = bytes.Clone(req.Data)
	if req.MaxFeePerGas != nil {
		req.MaxFeePerGas = new(big.Int).Set(req.MaxFeePerGas)
	}
	w := &work{req: req, strict: strict, initialContext: ctx, ready: make(chan struct{}), results: make(chan Result, 1), errors: make(chan error, 1)}
	w.initialDeadline, _ = ctx.Deadline()
	return w
}

func (m *Manager) validateRequest(req Request) error {
	if !m.initialized.Load() {
		return errors.New("transaction manager is not initialized")
	}
	if req.To == (common.Address{}) {
		return errors.New("nonzero transaction destination required")
	}
	if !req.Deadline.IsZero() && !time.Now().Before(req.Deadline) {
		return context.DeadlineExceeded
	}
	if m.cfg.BundleRouter != nil && req.Bundle.BlockNumber != 0 &&
		(req.Bundle.Earliest.After(req.Bundle.Latest) || !time.Now().Before(req.Bundle.Latest)) {
		return errors.New("invalid or expired bundle window")
	}
	if req.MaxFeePerGas != nil && (!uint256(req.MaxFeePerGas) || req.MaxFeePerGas.Sign() == 0) {
		return errors.New("invalid request fee ceiling")
	}
	return nil
}

func (m *Manager) reserveSlot(ctx context.Context, strict bool) error {
	select {
	case <-m.stopping:
		return ErrStopped
	default:
	}
	m.demand.Add(1)
	select {
	case m.slot <- struct{}{}:
		m.strict.Store(strict)
		return nil
	case <-ctx.Done():
		m.demand.Add(-1)
		return ctx.Err()
	case <-m.stopping:
		m.demand.Add(-1)
		return ErrStopped
	}
}

func (m *Manager) releaseSlot() {
	m.strict.Store(false)
	m.demand.Add(-1)
	<-m.slot
}

// handoff gives the worker ownership of the reserved slot on success.
func (m *Manager) handoff(ctx context.Context, w *work) error {
	select {
	case m.queue <- w:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-m.stopping:
		return ErrStopped
	}
}

func (m *Manager) admit(ctx context.Context, req Request, strict bool) (*work, bool) {
	w := newWork(ctx, req, strict)
	fail := func(err error) (*work, bool) {
		w.results <- Result{Err: err, NotAdmitted: true}
		close(w.ready)
		return w, true
	}
	if ctx.Err() != nil {
		return nil, false
	}
	if err := m.validateRequest(w.req); err != nil {
		return fail(err)
	}
	waitCtx, cancel := withOptionalDeadline(ctx, req.Deadline)
	defer cancel()
	err := m.reserveSlot(waitCtx, strict)
	if err == nil {
		err = m.handoff(waitCtx, w)
		if err == nil {
			return w, true
		}
		m.releaseSlot()
	}
	if ctx.Err() != nil && !errors.Is(err, ErrStopped) {
		return nil, false
	}
	return fail(err)
}

func withOptionalDeadline(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline)
}

// Start owns all accepted work. Shutdown stops intake, then observes/rebroadcasts
// existing signatures for a bounded drain; it never signs a different transaction.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.mu.Unlock()
	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			close(m.stopping)
			drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.ShutdownTimeout)
			for m.current != nil || m.pending != nil || len(m.group) != 0 {
				m.step(drain, false)
				if m.pending == nil {
					break
				}
				select {
				case <-drain.Done():
					goto drained
				case <-ticker.C:
				}
			}
		drained:
			cancel()
			if m.current != nil {
				m.finish(m.current, ErrStopped, nil)
			}
			for _, member := range m.group {
				m.finish(member, ErrStopped, nil)
			}
			return
		case w := <-m.queue:
			if len(w.following) > 0 {
				m.initialGroup(ctx, w)
			} else {
				m.current = w
				m.Metrics.begin(w.req)
				m.initial(ctx, w)
			}
		case <-ticker.C:
			m.step(ctx, true)
		}
	}
}

func (m *Manager) initial(ctx context.Context, w *work) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	caller := w.initialContext
	stopCaller := context.AfterFunc(caller, func() {
		if !errors.Is(caller.Err(), context.DeadlineExceeded) {
			cancel()
		}
	})
	defer stopCaller()
	defer func() { w.initialContext = nil }()
	if !w.initialDeadline.IsZero() {
		var c context.CancelFunc
		ctx, c = context.WithDeadline(ctx, w.initialDeadline)
		defer c()
	}
	if !w.req.Deadline.IsZero() {
		var c context.CancelFunc
		ctx, c = context.WithDeadline(ctx, w.req.Deadline)
		defer c()
	}
	if err := m.invalid(ctx, w); err != nil {
		m.finish(w, err, nil)
		return
	}
	m.warmBundleRoutes(ctx)
	m.observe(ctx)
	if m.pending != nil && len(m.pending.attempts) >= maxAttempts {
		m.finish(w, ErrBusy, nil)
		return
	}
	nonce, err := m.readMinedNonce(ctx)
	if err != nil {
		m.finish(w, protocolio.Failure("read mined nonce", err), nil)
		return
	}
	if nonce == math.MaxUint64 {
		m.finish(w, errors.New("inconsistent sending nonce"), nil)
		return
	}
	if m.pending != nil && nonce != m.pending.nonce {
		m.finish(w, ErrNonceConsumed, nil)
		return
	}
	remote, err := m.backend.PendingNonceAt(ctx, m.signer.Address())
	if err != nil {
		m.finish(w, protocolio.Failure("read pending nonce", err), nil)
		return
	}
	upper := nonce + 1
	if len(m.future) != 0 {
		upper = m.future[len(m.future)-1].nonce + 1
	}
	if m.pending == nil && remote != nonce || m.pending != nil && (remote < nonce || remote > upper) {
		m.finish(w, errors.New("signer has unknown pending work"), nil)
		return
	}
	floor := fees{}
	if m.pending != nil {
		floor = m.pending.accepted
	}
	tx, err := m.prepare(ctx, w, nonce, floor)
	if err != nil {
		m.finish(w, err, nil)
		return
	}
	standalone := m.pending == nil
	if standalone {
		m.pending = &pendingNonce{nonce: nonce}
	}
	stopCaller()
	m.capture(w, tx)
	req := w.req
	if req.Bundle.BlockNumber == 0 {
		req.Bundle = m.automaticBundleTarget(ctx, w.signedHead, req.Deadline)
	}
	private := standalone && w.strict && w.req.Bundle == (BundleTarget{}) &&
		w.req.Deadline.IsZero() && w.req.Obsolete == nil && !w.req.ConfirmAtInclusion
	m.pending.private = m.pending.private || private
	err = m.broadcast(ctx, tx, req, "initial", private)
	m.pending.recordBundleBlock(req.Bundle.BlockNumber)
	if !definiteRejection(err) {
		m.accept(tx)
	}
	m.pending.lastReplacement = time.Now()
	m.pending.lastBroadcast = time.Now()
	m.pending.retryBroadcast = err != nil
	if err != nil {
		m.report(w, err)
		if !w.strict && definiteRejection(err) {
			m.finish(w, err, nil)
		}
	}
}

func (m *Manager) invalid(ctx context.Context, w *work) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !w.req.Deadline.IsZero() && !time.Now().Before(w.req.Deadline) {
		return context.DeadlineExceeded
	}
	if m.cfg.BundleRouter != nil && w.req.Bundle.BlockNumber != 0 && !time.Now().Before(w.req.Bundle.Latest) {
		return context.DeadlineExceeded
	}
	if w.req.Obsolete != nil {
		obsolete, err := w.req.Obsolete(ctx)
		if err != nil {
			return protocolio.Failure("check request validity", err)
		}
		if obsolete {
			return ErrRequestObsolete
		}
	}
	return ctx.Err()
}
func (m *Manager) prepare(ctx context.Context, w *work, nonce uint64, floor fees) (*types.Transaction, error) {
	unsigned, head, err := m.buildUnsigned(ctx, w, nonce, floor)
	if err != nil {
		return nil, err
	}
	if err := m.checkFunding(ctx, unsigned); err != nil {
		return nil, err
	}
	if err := m.invalid(ctx, w); err != nil {
		return nil, err
	}
	if err := m.recheckNonce(ctx, nonce, m.pending == nil); err != nil {
		return nil, err
	}
	tx, err := m.signPrepared(ctx, w, unsigned)
	if err == nil {
		w.signedHead = head
	}
	return tx, err
}

// readMinedNonce waits for the sending endpoint to catch up to a confirmed
// receipt. The signing context bounds the wait and unknown pending work is
// still checked by the caller.
func (m *Manager) readMinedNonce(ctx context.Context) (uint64, error) {
	nonce, err := m.backend.NonceAt(ctx, m.signer.Address(), nil)
	if err != nil || nonce >= m.nonceFloor {
		return nonce, err
	}
	retry := time.NewTicker(min(m.cfg.PollInterval, 100*time.Millisecond))
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-retry.C:
			nonce, err = m.backend.NonceAt(ctx, m.signer.Address(), nil)
			if err != nil || nonce >= m.nonceFloor {
				return nonce, err
			}
		}
	}
}

func (m *Manager) recheckNonce(ctx context.Context, nonce uint64, requireIdle bool) error {
	fresh, err := m.readMinedNonce(ctx)
	if err != nil {
		return protocolio.Failure("recheck mined nonce before signing", err)
	}
	if fresh != nonce {
		return ErrNonceConsumed
	}
	if requireIdle {
		return m.checkPendingNonce(ctx, fresh)
	}
	return nil
}

func (m *Manager) buildUnsigned(ctx context.Context, w *work, nonce uint64, floor fees) (*types.Transaction, uint64, error) {
	gas, priced, head, list, err := m.quote(ctx, w.req, floor)
	if err != nil {
		return nil, 0, err
	}
	if target := w.req.Bundle.BlockNumber; m.cfg.BundleRouter != nil && target != 0 && target <= head {
		return nil, 0, errors.New("bundle target block has passed")
	}
	return types.NewTx(&types.DynamicFeeTx{ChainID: m.chainID, Nonce: nonce, To: &w.req.To, Data: w.req.Data, Gas: gas, GasTipCap: priced.tip, GasFeeCap: priced.cap, AccessList: list}), head, nil
}

func (m *Manager) signPrepared(ctx context.Context, w *work, unsigned *types.Transaction) (*types.Transaction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !w.signed && w.initialContext != nil {
		if err := w.initialContext.Err(); err != nil {
			return nil, err
		}
	}
	signed, err := m.signer.SignTx(ctx, unsigned, new(big.Int).Set(m.chainID))
	if err != nil {
		return nil, protocolio.Failure("sign transaction", err)
	}
	txSigner := types.LatestSignerForChainID(m.chainID)
	if signed == nil {
		return nil, errors.New("signer returned no transaction")
	}
	from, err := types.Sender(txSigner, signed)
	if err != nil || from != m.signer.Address() || signed.Type() != types.DynamicFeeTxType || txSigner.Hash(signed) != txSigner.Hash(unsigned) {
		return nil, errors.New("signer changed transaction payload")
	}
	return signed, nil
}
func (m *Manager) capture(w *work, tx *types.Transaction) {
	m.captureNonce(m.pending, w, tx)
	m.full.Store(len(m.pending.attempts) == maxAttempts)
}

func (m *Manager) captureNonce(nonce *pendingNonce, w *work, tx *types.Transaction) {
	for _, a := range nonce.attempts {
		if a.tx.Hash() == tx.Hash() && a.work == w {
			return
		}
	}
	nonce.attempts = append(nonce.attempts, attempt{tx: tx, work: w})
	w.owned = nonce
	m.Metrics.signed()
	if !w.signed {
		w.signed = true
		close(w.ready)
	}
	m.log.Info("transaction signed", "hash", tx.Hash().Hex(), "nonce", tx.Nonce(), "label", w.req.Label, "solver", w.req.Solver)
}
func (m *Manager) accept(tx *types.Transaction) {
	m.pending.accepted = fees{tip: tx.GasTipCap(), cap: tx.GasFeeCap()}
	m.mu.Lock()
	m.floor = fees{tip: tx.GasTipCap(), cap: tx.GasFeeCap()}
	m.mu.Unlock()
}
func (m *Manager) report(w *work, err error) {
	select {
	case w.errors <- err:
	default:
	}
}
func (m *Manager) finish(w *work, err error, receipt *types.Receipt) {
	if w.finished {
		return
	}
	result := Result{Err: err, Receipt: receipt}
	if w.owned != nil {
		for _, a := range w.owned.attempts {
			if a.work == w {
				result.Attempts = append(result.Attempts, a.tx.Hash())
				result.Hash = a.tx.Hash()
			}
		}
	}
	if receipt != nil {
		result.Hash = receipt.TxHash
	}
	w.finished = true
	m.Metrics.finish(w.req, result)
	w.results <- result
	if !w.signed {
		close(w.ready)
	}
	if m.current == w {
		m.current = nil
		m.releaseSlot()
	} else if len(m.group) != 0 && !slices.ContainsFunc(m.group, func(member *work) bool { return !member.finished }) {
		m.group = nil
		m.releaseSlot()
	}
}

func (m *Manager) step(ctx context.Context, replace bool) {
	if m.pending == nil {
		return
	}
	// Slow receipt lookups must not consume the next nonce check or fee decision.
	receipts, stopReceipts := context.WithTimeout(ctx, 15*time.Second)
	m.observe(receipts)
	stopReceipts()
	if m.expireStrictBundle(ctx) {
		return
	}
	for _, w := range m.group {
		if !w.strict && !w.finished && !time.Now().Before(w.req.Deadline) {
			m.finish(w, context.DeadlineExceeded, nil)
		}
	}
	w := m.current
	if w == nil && len(m.group) != 0 && m.pending != nil {
		head := m.pending.attempts[0].work
		if (head.strict || m.cfg.BundleRouter != nil) && !head.finished && (head.req.Deadline.IsZero() || time.Now().Before(head.req.Deadline)) {
			w = head
		}
	}
	if w == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if !w.req.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, w.req.Deadline)
		defer cancel()
	}
	if err := m.invalid(ctx, w); err != nil {
		m.report(w, err)
		// Failed business reads are not proof of obsolescence.
		expired := !w.req.Deadline.IsZero() && !time.Now().Before(w.req.Deadline)
		if !w.strict && (errors.Is(err, ErrRequestObsolete) || expired) {
			m.finish(w, err, nil)
		}
		return
	}
	nonce, err := m.backend.NonceAt(ctx, m.signer.Address(), nil)
	if err != nil {
		m.report(w, protocolio.Failure("read active nonce", err))
		return
	}
	if nonce > m.pending.nonce {
		m.report(w, ErrNonceConsumed)
		return
	}
	var latest *types.Transaction
	for i := len(m.pending.attempts) - 1; i >= 0; i-- {
		if m.pending.attempts[i].work == w {
			latest = m.pending.attempts[i].tx
			break
		}
	}
	if latest == nil {
		return
	}
	kind := "rebroadcast"
	replaceDue := replace && time.Since(m.pending.lastReplacement) >= m.cfg.ReplacementInterval
	req := w.req
	var head uint64
	if replaceDue || m.cfg.BundleRouter != nil {
		head, err = m.latestDeliveryHead(ctx)
		if err != nil {
			m.report(w, err)
			if m.cfg.BundleRouter != nil {
				return
			}
		}
	}
	if m.cfg.BundleRouter != nil {
		if req.Bundle.BlockNumber == 0 {
			req.Bundle = m.automaticBundleTarget(ctx, head, req.Deadline)
		}
		if req.Bundle.BlockNumber <= head || !time.Now().Before(req.Bundle.Latest) {
			return
		}
	}
	if replaceDue {
		m.pending.lastReplacement = time.Now()
		if head > w.signedHead {
			if len(m.pending.attempts) >= maxAttempts {
				m.report(w, ErrBusy)
			} else if tx, err := m.prepare(ctx, w, m.pending.nonce, m.pending.accepted); err != nil {
				m.report(w, err)
			} else {
				m.capture(w, tx)
				latest, kind = tx, "replacement"
				if m.cfg.BundleRouter != nil && w.req.Bundle.BlockNumber == 0 {
					req.Bundle = m.automaticBundleTarget(ctx, w.signedHead, req.Deadline)
				}
			}
		}
	}
	interval := m.cfg.ReplacementInterval
	if m.pending.retryBroadcast {
		interval = min(interval, 5*time.Second)
	}
	newTarget := m.cfg.BundleRouter != nil && req.Bundle.BlockNumber != m.pending.lastBundleBlock
	if kind == "rebroadcast" && !newTarget && time.Since(m.pending.lastBroadcast) < interval {
		return
	}
	if m.cfg.BundleRouter != nil && len(m.future) > 0 {
		err = m.rebroadcastBundleGroup(ctx, w, latest, req.Bundle, kind)
	} else {
		err = m.broadcast(ctx, latest, req, kind, false)
	}
	m.pending.lastBroadcast = time.Now()
	m.pending.recordBundleBlock(req.Bundle.BlockNumber)
	m.pending.retryBroadcast = err != nil
	if !definiteRejection(err) {
		m.accept(latest)
	}
	if err != nil {
		m.report(w, err)
	}
}

// observe checks each owned nonce, including higher nonces whose receipts are
// already available while a predecessor's proof is delayed.
func (m *Manager) observe(ctx context.Context) bool {
	if m.pending == nil || ctx.Err() != nil {
		return false
	}
	confirmed := m.observeNonce(ctx, m.pending)
	for _, pending := range m.future {
		confirmed = m.observeNonce(ctx, pending) || confirmed
	}
	if !m.pending.resolved {
		return confirmed
	}
	m.advanceResolvedNonces()
	return confirmed
}

func (m *Manager) advanceResolvedNonces() {
	for m.pending != nil && m.pending.resolved {
		m.pending = nil
		if len(m.future) != 0 {
			m.pending = m.future[0]
			m.future[0] = nil
			m.future = m.future[1:]
		}
	}
	m.full.Store(false)
	m.mu.Lock()
	m.floor = fees{}
	if m.pending != nil {
		m.floor = m.pending.accepted
	}
	m.mu.Unlock()
}

func (m *Manager) observeNonce(ctx context.Context, pending *pendingNonce) bool {
	if pending.resolved {
		return false
	}
	var reportTo *work
	if pending == m.pending {
		reportTo = m.current
	}
	if reportTo == nil && len(pending.attempts) != 0 {
		reportTo = pending.attempts[0].work
	}
	count := len(pending.attempts)
	priority := -1
	if count > pending.observedAttempts && !pending.prioritizedLast {
		priority = count - 1
		pending.observedAttempts = count
	}
	for checked := 0; checked < count; checked++ {
		if ctx.Err() != nil {
			break
		}
		index := pending.receiptCursor
		if checked == 0 && priority >= 0 {
			index = priority
			pending.prioritizedLast = true
		} else {
			pending.prioritizedLast = false
			if index == priority {
				index = (index + 1) % count
			}
			// Advance before I/O so a timed-out sweep resumes beyond this attempt.
			pending.receiptCursor = (index + 1) % count
		}
		a := pending.attempts[index]
		read, cancel := context.WithTimeout(ctx, 2*time.Second)
		receipt, err := m.backend.TransactionReceipt(read, a.tx.Hash())
		cancel()
		if errors.Is(err, ethereum.NotFound) {
			continue
		}
		if err != nil {
			if reportTo != nil {
				m.report(reportTo, protocolio.Failure("read transaction receipt", err))
			}
			continue
		}
		if _, err = executionFromReceipt(receipt, a.tx.Hash()); err != nil {
			if reportTo != nil {
				m.report(reportTo, err)
			}
			continue
		}
		// Identical signatures retain their first request owner and its
		// confirmation policy regardless of poll order.
		for _, owned := range pending.attempts {
			if owned.tx.Hash() == receipt.TxHash {
				a = owned
				break
			}
		}
		depth := m.cfg.Confirmations
		if a.work.req.ConfirmAtInclusion {
			depth = 0
		}
		receipt, err = confirmReceipt(ctx, m.backend, receipt, depth)
		if err != nil {
			if reportTo != nil {
				m.report(reportTo, err)
			}
			continue
		}
		if receipt == nil {
			continue
		}
		m.Metrics.receipt(a.work.req, receipt)
		m.finish(a.work, nil, receipt)
		if m.current != nil && m.current.signed && (m.current.owned == pending || pending == m.pending) {
			m.finish(m.current, ErrNonceConsumed, nil)
		}
		m.nonceFloor = max(m.nonceFloor, pending.nonce+1)
		pending.resolved = true
		return true
	}
	return false
}

func (m *Manager) checkFunding(ctx context.Context, tx *types.Transaction) error {
	cost := tx.Cost()
	for _, nonce := range m.future {
		if !nonce.resolved {
			cost.Add(cost, nonce.attempts[0].tx.Cost())
		}
	}
	return m.checkCost(ctx, cost)
}

func (m *Manager) checkCost(ctx context.Context, cost *big.Int) error {
	if !uint256(cost) {
		return errors.New("invalid maximum transaction cost")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	balance, err := m.backend.TransactionSenderBalanceAt(ctx, m.signer.Address(), nil)
	if err != nil {
		return protocolio.Failure("read transaction sender balance", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !uint256(balance) {
		return errors.New("invalid transaction sender balance")
	}
	if balance.Cmp(cost) < 0 {
		return errors.New("insufficient transaction funding")
	}
	return nil
}
func uint256(n *big.Int) bool { return n != nil && n.Sign() >= 0 && n.BitLen() <= 256 }
func bump(n *big.Int) *big.Int {
	step := new(big.Int).Div(new(big.Int).Add(n, big.NewInt(7)), big.NewInt(8))
	if step.Sign() == 0 {
		step.SetInt64(1)
	}
	return new(big.Int).Add(n, step)
}

func (m *Manager) price(ctx context.Context, req Request, floor fees) (fees, *types.Header, error) {
	header, err := m.backend.HeaderByNumber(ctx, nil)
	if err != nil {
		return fees{}, nil, protocolio.Failure("read fee header", err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || !uint256(header.BaseFee) || header.GasLimit == 0 {
		return fees{}, nil, errors.New("invalid EIP-1559 fee header")
	}
	tip, base, err := m.feeHistory(ctx, header, req.FeeHistoryPolicy)
	if err != nil {
		return fees{}, nil, err
	}
	cap := new(big.Int).Add(new(big.Int).Mul(base, big.NewInt(2)), tip)
	limit := new(big.Int).Set(m.feeLimit)
	if req.MaxFeePerGas != nil && req.MaxFeePerGas.Cmp(limit) < 0 {
		limit.Set(req.MaxFeePerGas)
	}
	if cap.Cmp(limit) > 0 {
		cap.Set(limit)
	}
	if floor.cap != nil {
		if n := bump(floor.tip); tip.Cmp(n) < 0 {
			tip = n
		}
		if n := bump(floor.cap); cap.Cmp(n) < 0 {
			cap = n
		}
	}
	minimum := new(big.Int).Add(base, tip)
	if !uint256(cap) || minimum.Cmp(limit) > 0 || floor.cap != nil && cap.Cmp(limit) > 0 {
		return fees{}, nil, ErrFeeLimitReached
	}
	if cap.Cmp(limit) > 0 {
		cap.Set(limit)
	}
	return fees{tip: tip, cap: cap}, header, nil
}
func (m *Manager) MaxFeePerGas(ctx context.Context) (*big.Int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	m.mu.Lock()
	floor := m.floor
	m.mu.Unlock()
	priced, _, err := m.price(ctx, Request{}, floor)
	if err != nil {
		return nil, err
	}
	ceiling := bump(priced.cap)
	if ceiling.Cmp(m.feeLimit) > 0 {
		ceiling.Set(m.feeLimit)
	}
	return ceiling, nil
}
func (m *Manager) quote(ctx context.Context, req Request, floor fees) (uint64, fees, uint64, types.AccessList, error) {
	priced, header, err := m.price(ctx, req, floor)
	if err != nil {
		return 0, fees{}, 0, nil, err
	}
	limit := min(m.cfg.MaxGas, header.GasLimit)
	msg := ethereum.CallMsg{From: m.signer.Address(), To: &req.To, Data: req.Data, Gas: limit, GasFeeCap: priced.cap, GasTipCap: priced.tip}
	gas, list, err := m.estimateGas(ctx, req, msg, header)
	if err != nil {
		return 0, fees{}, 0, nil, protocolio.Failure("estimate transaction gas", err)
	}
	if gas == 0 || gas > limit {
		return 0, fees{}, 0, nil, errors.New("transaction gas exceeds budget or block limit")
	}
	margin := gas / 10
	if gas%10 != 0 {
		margin++
	}
	if gas > math.MaxUint64-margin {
		return 0, fees{}, 0, nil, errors.New("transaction gas overflows")
	}
	return min(gas+margin, limit), priced, header.Number.Uint64(), list, nil
}
func (m *Manager) broadcast(ctx context.Context, tx *types.Transaction, req Request, kind string, private bool) (err error) {
	if m.cfg.BundleRouter != nil {
		err = m.deliverBundle(ctx, []*types.Transaction{tx}, req.Bundle, req, kind, private)
		m.Metrics.broadcast(req, kind, err)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() { m.Metrics.broadcast(req, kind, err) }()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = m.backend.SendTransaction(ctx, tx)
	if err != nil {
		message := strings.ToLower(err.Error())
		if !strings.Contains(message, "already known") && !strings.Contains(message, "already imported") {
			return protocolio.Failure("broadcast transaction; ownership retained", err)
		}
	}
	return nil
}
func definiteRejection(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	// Operation wrappers render no provider text; classify their causes.
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		message := strings.ToLower(cause.Error())
		for _, text := range []string{"nonce too low", "nonce is too low", "nonce has already been used", "underpriced", "insufficient funds", "intrinsic gas", "exceeds block gas", "invalid sender"} {
			if strings.Contains(message, text) {
				return true
			}
		}
	}
	return false
}
