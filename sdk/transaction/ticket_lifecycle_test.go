package transaction

import (
	"context"
	"errors"
	"math"
	"math/big"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-logr/logr"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
)

func TestTicketAdmissionBeforeSigning(t *testing.T) {
	var detached Sender
	req := ExecutionRequest{To: common.Address{1}}
	ctx := t.Context()
	if err := detached.Submit(ctx, req); err == nil {
		t.Fatal("missing manager accepted")
	}
	if _, err := detached.SubmitGroup(ctx, []ExecutionRequest{req}); err == nil {
		t.Fatal("missing manager accepted a group")
	}
	synctest.Test(t, func(t *testing.T) {
		b := newPracticalChain()
		m := practicalManager(t, b, practicalSigning(t, "1"), 0)
		s := m.Sender("test")
		if _, err := s.SubmitGroup(t.Context(), nil); err == nil {
			t.Fatal("empty group admitted")
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := s.Submit(canceled, req); !errors.Is(err, context.Canceled) || s.Busy() {
			t.Fatal(err)
		}
		if _, err := s.SubmitGroup(t.Context(), []ExecutionRequest{{}}); err == nil || s.Busy() {
			t.Fatal(err)
		}
		if result, err := s.Poll(t.Context()); result != nil || err != nil {
			t.Fatal(result, err)
		}
		if err := s.Submit(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if err := s.Submit(t.Context(), req); !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
		if _, err := s.SubmitGroup(t.Context(), []ExecutionRequest{req}); !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
		if out, err := s.Poll(canceled); !errors.Is(err, context.Canceled) || out != nil || !s.Busy() {
			t.Fatal(out, err)
		}
		b.mine(practicalAttempt(t, b, 1), types.ReceiptStatusSuccessful, 0)
		if out := practicalExecution(t, s); out == nil || s.Busy() {
			t.Fatal("canonical result did not release ticket")
		}
	})
}

func TestPollingRetainsAmbiguousSignedResult(t *testing.T) {
	hash := common.Hash{1}
	for _, mode := range []string{"interrupted", "competing winner", "unusable receipt"} {
		req := newWork(t.Context(), Request{}, true)
		s := Sender{active: req}
		var want error
		switch mode {
		case "interrupted":
			want = context.DeadlineExceeded
			req.results <- Result{Hash: hash, Err: want}
		case "competing winner":
			want = ErrNonceConsumed
			req.results <- Result{Hash: hash, Err: want}
		case "unusable receipt":
			req.results <- Result{Hash: hash, Receipt: &types.Receipt{TxHash: common.Hash{2}}}
		}
		result, err := s.Poll(t.Context())
		if result != nil || err == nil || want != nil && !errors.Is(err, want) || s.Busy() != (mode == "interrupted") {
			t.Fatalf("%s: %+v, %v", mode, result, err)
		}
		if mode == "interrupted" {
			if _, err := s.Poll(t.Context()); !errors.Is(err, want) || !s.Busy() {
				t.Fatal("ambiguity lost on the second poll")
			}
		}
	}
}

func TestPreparedGroupWaitsForSignedAttemptCapacity(t *testing.T) {
	for _, mode := range []string{"capacity restored", "cancel", "stop"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, err := New(newPracticalChain(), practicalSigning(t, "1"), big.NewInt(1), Config{MaxFeeGwei: 1, PollInterval: time.Second}, logr.Discard())
				if err != nil {
					t.Fatal(err)
				}
				if err = m.Initialize(t.Context()); err != nil {
					t.Fatal(err)
				}
				m.full.Store(true)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				called := false
				discoveryErr := errors.New("no requests available")
				done := make(chan error, 1)
				go func() {
					_, err := m.SendPreparedGroup(ctx, func(context.Context) ([]Request, time.Time, error) {
						called = true
						return nil, time.Time{}, discoveryErr
					})
					done <- err
				}()
				synctest.Wait()
				if called {
					t.Fatal("prepared new work before attempt capacity returned")
				}
				want := discoveryErr
				switch mode {
				case "capacity restored":
					m.full.Store(false)
				case "cancel":
					cancel()
					want = context.Canceled
				case "stop":
					close(m.stopping)
					want = ErrStopped
				}
				if err := <-done; !errors.Is(err, want) || called != (mode == "capacity restored") || len(m.slot) != 0 {
					t.Fatal(called, err)
				}
			})
		})
	}
}

func TestQueueCancellationAndStopReleaseBlockedCallers(t *testing.T) {
	for _, mode := range []string{"before enqueue", "queue full", "during result", "stop before enqueue", "stop with waiting caller"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := NewBatchQueue[int, int](nil, 1, 1, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if mode == "before enqueue" {
					cancel()
				}
				if mode == "queue full" || mode == "stop before enqueue" {
					q.jobs <- &batchJob[int, int]{}
				}
				done := make(chan error, 1)
				go func() { _, err := q.Send(ctx, 3); done <- err }()
				synctest.Wait()
				want := error(context.Canceled)
				switch mode {
				case "stop before enqueue", "stop with waiting caller":
					stopped, stop := context.WithCancel(t.Context())
					stop()
					q.Run(stopped)
					want = ErrStopped
				default:
					cancel()
				}
				if err := <-done; !errors.Is(err, want) {
					t.Fatal(err)
				}
			})
		})
	}
}

type receiptWitnessReader struct {
	*practicalChain
	mode  string
	fault error
}

func (r *receiptWitnessReader) BatchRead(ctx context.Context, req []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	if r.mode == "batch" {
		return nil, r.fault
	}
	out := make([]protocolio.ReadResult, len(req))
	for i, v := range req {
		out[i].Header, out[i].Err = r.practicalChain.HeaderByNumber(ctx, v.Block)
	}
	switch r.mode {
	case "latest RPC":
		out[1].Err = r.fault
	case "nil latest":
		out[1].Header = nil
	case "unknown witness":
		out[0].Err = ethereum.NotFound
	case "witness RPC":
		out[0].Err = r.fault
	case "malformed witness":
		out[0].Header = &types.Header{}
	case "missing parent":
		head := types.CopyHeader(out[0].Header)
		head.ParentHash = common.Hash{99}
		out[0].Header = head
	}
	return out, nil
}
func (r *receiptWitnessReader) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if r.mode == "canonical recheck" {
		return nil, r.fault
	}
	return r.practicalChain.HeaderByNumber(ctx, n)
}
func TestReceiptConfirmationFailsClosedOnIncompleteHeaderReads(t *testing.T) {
	for _, mode := range []string{"batch", "latest RPC", "nil latest", "unknown witness", "witness RPC", "malformed witness", "missing parent", "canonical recheck"} {
		t.Run(mode, func(t *testing.T) {
			b := newPracticalChain()
			tx := types.NewTx(&types.DynamicFeeTx{Nonce: 0})
			b.mine(tx, 1, 1)
			receipt, err := b.TransactionReceipt(t.Context(), tx.Hash())
			if err != nil {
				t.Fatal(err)
			}
			r := &receiptWitnessReader{practicalChain: b, mode: mode, fault: errors.New("header RPC unavailable")}
			out, err := confirmReceipt(t.Context(), r, receipt, 1)
			if out != nil || (err == nil) != (mode == "unknown witness") {
				t.Fatal(out, err)
			}
			switch mode {
			case "canonical recheck", "latest RPC", "witness RPC", "batch":
				if !errors.Is(err, r.fault) {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPrepareGroupDoesNotBroadcastOnPartialSignatureOrNonceLoss(t *testing.T) {
	for _, mode := range []string{"different windows", "mined read", "pending read", "foreign pending", "nonce overflow", "pricing error", "nonce changed", "obsolete member", "second signature"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newPracticalChain()
				fault := errors.New("RPC interrupted")
				var mined int
				backend := scriptedNonceBackend{practicalChain: b, mined: func() (uint64, error) {
					mined++
					if mode == "mined read" && mined == 2 {
						return 0, fault
					}
					if mode == "nonce overflow" && mined >= 2 {
						return math.MaxUint64 - 1, nil
					}
					if mode == "nonce changed" && mined == 3 {
						return 1, nil
					}
					return 0, nil
				}, waiting: func() (uint64, error) {
					if mode == "foreign pending" {
						return 1, nil
					}
					if mode == "pending read" {
						return 0, fault
					}
					if mode == "nonce overflow" {
						return math.MaxUint64 - 1, nil
					}
					return 0, nil
				}}
				s := &practicalSigner{Signer: practicalSigning(t, "1")}
				if mode == "second signature" {
					s.sign = func(ctx context.Context, tx *types.Transaction, id *big.Int) (*types.Transaction, error) {
						if tx.Nonce() > 0 {
							return nil, fault
						}
						return s.Signer.SignTx(ctx, tx, id)
					}
				}
				cfg := Config{MaxFeeGwei: 99}
				if mode == "different windows" {
					cfg.BundleRouter = &BundleRouter{}
				}
				m := practicalManagerConfig(t, backend, s, cfg)
				req := Request{To: common.Address{1}, Deadline: time.Now().Add(time.Minute)}
				pair := []Request{req, req}
				switch mode {
				case "different windows":
					pair[0].Bundle = BundleTarget{BlockNumber: 1, Latest: req.Deadline}
				case "obsolete member":
					pair[1].Obsolete = func(context.Context) (bool, error) { return true, nil }
				case "pricing error":
					pair[1].MaxFeePerGas = big.NewInt(1)
				}
				result, err := m.SendPreparedGroup(t.Context(), func(context.Context) ([]Request, time.Time, error) { return pair, time.Now().Add(time.Second), nil })
				if err != nil {
					t.Fatal(err)
				}
				for _, ch := range result {
					r := <-ch
					if r.Err == nil || r.Uncertain() || r.Included() {
						t.Fatal(r)
					}
				}
				synctest.Wait()
				if len(b.attempts()) != 0 || !m.LaneReady() {
					t.Fatal("broadcast or retained unsigned group")
				}
			})
		})
	}
}

type failedBroadcastBackend struct {
	*practicalChain
	err error
}

func (b failedBroadcastBackend) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	if err := b.practicalChain.SendTransaction(ctx, tx); err != nil {
		return err
	}
	return b.err
}
func TestLostBroadcastAcknowledgmentPreservesEveryGroupTicket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		fault := errors.New("connection reset after upload")
		m := practicalManagerConfig(t, failedBroadcastBackend{chain, fault}, practicalSigning(t, "1"), Config{MaxFeeGwei: 99, PollInterval: time.Second})
		s := m.Sender("keeper")
		group, err := s.SubmitGroup(t.Context(), []ExecutionRequest{{To: common.Address{1}}, {To: common.Address{2}}})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		txs := chain.attempts()
		if len(txs) != 2 {
			t.Fatal(len(txs))
		}
		for i, ticket := range group {
			if result, err := ticket.Poll(t.Context()); result != nil || !errors.Is(err, fault) || !ticket.Signed() || !ticket.Busy() {
				t.Fatalf("lost member %d on failed broadcast: %v %v", i, result, err)
			}
			chain.mine(txs[i], 1, 0)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		for i, ticket := range group {
			result, err := ticket.Poll(t.Context())
			if err != nil || result == nil || result.Hash != txs[i].Hash() || ticket.Busy() {
				t.Fatal(result, err)
			}
		}
	})
}

func TestQueuedGroupReplacesOnlyThePreviouslyOwnedNonce(t *testing.T) {
	for _, consumed := range []bool{false, true} {
		t.Run(strconv.FormatBool(consumed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newPracticalChain()
				m := practicalManagerConfig(t, b, practicalSigning(t, "1"), Config{MaxFeeGwei: 100, PollInterval: time.Second, ReplacementInterval: time.Hour})
				initial, ok := m.SendAsync(t.Context(), Request{To: common.Address{1}, Deadline: time.Now().Add(time.Second)})
				if !ok {
					t.Fatal("failed to enroll previous request")
				}
				old := practicalAttempt(t, b, 1)
				if result := <-initial; !result.Uncertain() || !errors.Is(result.Err, context.DeadlineExceeded) {
					t.Fatal(result)
				}
				if consumed {
					b.mu.Lock()
					b.nonce = old.Nonce() + 1
					b.mu.Unlock()
				}
				sender := m.Sender("keeper")
				tickets, err := sender.SubmitGroup(t.Context(), []ExecutionRequest{{To: common.Address{2}}, {To: common.Address{3}}})
				if err != nil {
					t.Fatal(err)
				}
				if result, err := tickets[1].Poll(t.Context()); !errors.Is(err, ErrBusy) || result != nil || tickets[1].Signed() {
					t.Fatal(result, err)
				}
				if consumed {
					if result, err := tickets[0].Poll(t.Context()); !errors.Is(err, ErrNonceConsumed) || result != nil || tickets[0].Signed() {
						t.Fatal(result, err)
					}
					return
				}
				next := practicalAttempt(t, b, 2)
				if !tickets[0].Signed() || next.Nonce() != old.Nonce() || next.Hash() == old.Hash() {
					t.Fatal("new head did not replace old identity")
				}
				b.mine(old, 1, 0)
				time.Sleep(time.Second)
				synctest.Wait()
				if result, err := tickets[0].Poll(t.Context()); !errors.Is(err, ErrNonceConsumed) || result != nil || tickets[0].Busy() {
					t.Fatal(result, err)
				}
			})
		})
	}
}

type optimizerFailure struct {
	*practicalChain
	mode string
}

func (b optimizerFailure) OptimizedAccessList(ctx context.Context, _ ethereum.CallMsg, _ *types.Header) types.AccessList {
	if b.mode == "timed out" {
		<-ctx.Done()
	}
	return types.AccessList{{Address: common.Address{1}}}
}
func (b optimizerFailure) EstimateGas(_ context.Context, msg ethereum.CallMsg) (uint64, error) {
	if len(msg.AccessList) > 0 {
		switch b.mode {
		case "RPC", "timed out":
			return 0, context.Canceled
		case "no savings":
			return 24000, nil
		}
	}
	if b.mode == "base error" {
		return 0, context.Canceled
	}
	return 21000, nil
}
func TestOptionalGasOptimizationHonorsBaselineAndTimeout(t *testing.T) {
	for _, mode := range []string{"RPC", "timed out", "no savings", "base error"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := optimizerFailure{newPracticalChain(), mode}
				m, err := New(b, practicalSigning(t, "1"), big.NewInt(1), Config{MaxFeeGwei: 99}, logr.Discard())
				if err != nil {
					t.Fatal(err)
				}
				gas, _, _, list, err := m.quote(t.Context(), Request{To: common.Address{1}, OptimizeAccessList: true}, fees{})
				if mode == "base error" {
					if !errors.Is(err, context.Canceled) || gas != 0 {
						t.Fatal(gas, err)
					}
					return
				}
				if err != nil || list != nil || gas != 23100 {
					t.Fatal(gas, list, err)
				}
			})
		})
	}
}

type expiryEvidence struct {
	*practicalChain
	mode     string
	numbered int
}

func (b *expiryEvidence) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n == nil {
		switch b.mode {
		case "head fails":
			return nil, context.Canceled
		case "head overflows":
			return &types.Header{Number: new(big.Int).SetUint64(math.MaxUint64)}, nil
		}
	}
	if n != nil {
		b.numbered++
		switch {
		case b.mode == "missing witness" && b.numbered == 1:
			return nil, nil
		case b.mode == "witness changed" && b.numbered == 2:
			return &types.Header{Number: n}, nil
		}
	}
	return b.practicalChain.HeaderByNumber(ctx, n)
}
func (b *expiryEvidence) PendingNonceAt(ctx context.Context, a common.Address) (uint64, error) {
	if b.mode == "pending nonce changed" {
		return 1, nil
	}
	return b.practicalChain.PendingNonceAt(ctx, a)
}
func TestExpiryRequiresStableUnusedNonceAcrossEveryWindow(t *testing.T) {
	for _, mode := range []string{"private route", "missing target", "head fails", "head overflows", "missing witness", "witness changed", "pending nonce changed"} {
		t.Run(mode, func(t *testing.T) {
			b := &expiryEvidence{practicalChain: newPracticalChain(), mode: mode}
			for range 4 {
				b.advanceLocked("")
			}
			m, err := New(b, practicalSigning(t, "1"), big.NewInt(1), Config{MaxFeeGwei: 99, Confirmations: 1, BundleRouter: &BundleRouter{}}, logr.Discard())
			if err != nil {
				t.Fatal(err)
			}
			w := newWork(t.Context(), Request{Deadline: time.Now().Add(-time.Second)}, true)
			m.current = w
			m.pending = &pendingNonce{maxBundleBlock: 1}
			m.capture(w, types.NewTx(&types.DynamicFeeTx{Nonce: 0}))
			if mode == "private route" {
				m.pending.private = true
			}
			if mode == "missing target" {
				m.pending.maxBundleBlock = 0
			}
			if m.expireStrictBundle(t.Context()) || m.current != w || m.pending == nil || m.pending.resolved || !w.signed {
				t.Fatal("released live nonce on incomplete expiry evidence")
			}
		})
	}
}

func TestSigningStopsWhenRequestOrDeliveryWindowCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newPracticalChain()
		b.advanceLocked("")
		s := &practicalSigner{Signer: practicalSigning(t, "1")}
		m, err := New(b, s, big.NewInt(1), Config{MaxFeeGwei: 99, BundleRouter: &BundleRouter{}}, logr.Discard())
		if err != nil {
			t.Fatal(err)
		}
		if err = m.Initialize(t.Context()); err != nil {
			t.Fatal(err)
		}
		req := Request{To: common.Address{1}, Bundle: BundleTarget{BlockNumber: 1, Latest: time.Now().Add(time.Second)}}
		w := newWork(t.Context(), req, true)
		if tx, _, err := m.buildUnsigned(t.Context(), w, 0, fees{}); err == nil || tx != nil {
			t.Fatal("accepted passed bundle block")
		}
		time.Sleep(time.Second)
		if err = m.validateRequest(req); err == nil {
			t.Fatal("accepted closed bundle window")
		}
		if err = m.invalid(t.Context(), w); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		w.req.Deadline = time.Now()
		if err = m.invalid(t.Context(), w); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if tx, err := m.signPrepared(ctx, w, nil); !errors.Is(err, context.Canceled) || tx != nil {
			t.Fatal(tx, err)
		}
		w.initialContext = ctx
		if tx, err := m.signPrepared(t.Context(), w, nil); !errors.Is(err, context.Canceled) || tx != nil || s.calls.Load() != 0 {
			t.Fatal(tx, err)
		}
	})
}

func TestCostAndNonceReadsRespectCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newPracticalChain()
		b.funding = func(ctx context.Context) error { <-ctx.Done(); return nil }
		m, err := New(b, practicalSigning(t, "1"), big.NewInt(1), Config{MaxFeeGwei: 99}, logr.Discard())
		if err != nil {
			t.Fatal(err)
		}
		if err := m.checkCost(t.Context(), new(big.Int).Lsh(big.NewInt(1), 256)); err == nil {
			t.Fatal("accepted an unrepresentable funding requirement")
		}
		if err := m.checkCost(t.Context(), big.NewInt(1)); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		m.nonceFloor = 2
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if _, err := m.readMinedNonce(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
}
