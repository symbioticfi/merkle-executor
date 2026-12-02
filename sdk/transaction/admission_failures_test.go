package transaction

import (
	"context"
	"errors"
	"math"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-logr/logr"
)

type scriptedNonceBackend struct {
	*practicalChain
	mined   func() (uint64, error)
	waiting func() (uint64, error)
}

func (b scriptedNonceBackend) NonceAt(ctx context.Context, address common.Address, block *big.Int) (uint64, error) {
	if b.mined != nil {
		return b.mined()
	}
	return b.practicalChain.NonceAt(ctx, address, block)
}
func (b scriptedNonceBackend) PendingNonceAt(ctx context.Context, address common.Address) (uint64, error) {
	if b.waiting != nil {
		return b.waiting()
	}
	return b.practicalChain.PendingNonceAt(ctx, address)
}

func TestUninitializedOrCanceledAdmissionNeverPublishesWork(t *testing.T) {
	chain := newPracticalChain()
	signing := practicalSigning(t, "1")
	for _, cfg := range []Config{{Confirmations: 1025}, {PollInterval: -1}} {
		if _, err := New(chain, signing, big.NewInt(1), cfg, logr.Discard()); err == nil {
			t.Fatal("invalid manager configuration accepted")
		}
	}
	m, err := New(chain, signing, big.NewInt(1), Config{MaxFeeGwei: 99, Confirmations: 8}, logr.Discard())
	if err != nil || m.Confirmations() != 8 {
		t.Fatal(m, err)
	}
	req := Request{To: common.Address{1}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Initialize(ctx); !errors.Is(err, context.Canceled) || m.Ready() {
		t.Fatalf("canceled initialization err=%v ready=%v", err, m.Ready())
	}
	if r := m.Send(ctx, req); !r.NotAdmitted || !errors.Is(r.Err, context.Canceled) {
		t.Fatal(r)
	}
	if r, err := m.SendPreparedGroup(t.Context(), nil); r != nil || err == nil {
		t.Fatalf("uninitialized group: %v %v", r, err)
	}
	fault := errors.New("nonce read unavailable")
	m.backend = scriptedNonceBackend{practicalChain: chain, mined: func() (uint64, error) { return 0, fault }}
	if err := m.Initialize(t.Context()); !errors.Is(err, fault) || m.Ready() {
		t.Fatal(err)
	}
}

func TestManagerAdmissionWaitsReleaseLaneOnShutdownOrCancellation(t *testing.T) {
	for _, mode := range []string{"handoff cancellation", "handoff shutdown", "queued cancellation", "queued shutdown", "after shutdown", "group cutoff"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, err := New(newPracticalChain(), practicalSigning(t, "1"), big.NewInt(1), Config{MaxFeeGwei: 1}, logr.Discard())
				if err != nil {
					t.Fatal(err)
				}
				if err = m.Initialize(t.Context()); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if mode == "queued cancellation" || mode == "queued shutdown" {
					if err := m.reserveSlot(ctx, false); err != nil {
						t.Fatal(err)
					}
					defer m.releaseSlot()
				}
				if mode == "after shutdown" {
					close(m.stopping)
				}
				done := make(chan error, 1)
				go func() {
					if mode == "group cutoff" {
						_, err := m.SendPreparedGroup(ctx, func(context.Context) ([]Request, time.Time, error) {
							return []Request{{To: common.Address{1}}}, time.Now().Add(time.Millisecond), nil
						})
						done <- err
						return
					}
					r := m.Send(ctx, Request{To: common.Address{1}})
					if !r.NotAdmitted || r.Uncertain() {
						t.Error("failed intake owns a signature")
					}
					done <- r.Err
				}()
				synctest.Wait()
				want := error(ErrStopped)
				switch mode {
				case "handoff cancellation", "queued cancellation":
					cancel()
					want = context.Canceled
				case "handoff shutdown", "queued shutdown":
					close(m.stopping)
				case "group cutoff":
					want = context.DeadlineExceeded
				}
				if err := <-done; !errors.Is(err, want) {
					t.Fatalf("%s: %v", mode, err)
				}
				if m.current != nil || m.pending != nil {
					t.Fatal("lost unsigned intake ownership")
				}
			})
		})
	}
}

func TestWorkerRejectsInvalidNonceAndSignerEvidence(t *testing.T) {
	for _, mode := range []string{"initial nonce error", "max nonce", "initial pending error", "recheck mined error", "mined changed", "recheck pending error", "signer returned nil", "signer error", "obsolete", "unavailable business read", "deadline from sender"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chain := newPracticalChain()
				fault := errors.New("temporarily unavailable")
				var mined, pending int
				b := scriptedNonceBackend{practicalChain: chain, mined: func() (uint64, error) {
					mined++
					switch {
					case mode == "initial nonce error" && mined == 2, mode == "recheck mined error" && mined == 3:
						return 0, fault
					case mode == "max nonce" && mined == 2:
						return math.MaxUint64, nil
					case mode == "mined changed" && mined == 3:
						return 1, nil
					}
					return 0, nil
				}, waiting: func() (uint64, error) {
					pending++
					if mode == "initial pending error" && pending == 1 || mode == "recheck pending error" && pending == 2 {
						return 0, fault
					}
					return 0, nil
				}}
				s := &practicalSigner{Signer: practicalSigning(t, "1")}
				if mode == "signer error" || mode == "signer returned nil" {
					s.sign = func(context.Context, *types.Transaction, *big.Int) (*types.Transaction, error) {
						if mode == "signer error" {
							return nil, fault
						}
						return nil, nil
					}
				}
				m := practicalManagerConfig(t, b, s, Config{MaxFeeGwei: 99})
				req := Request{To: common.Address{1}}
				switch mode {
				case "obsolete":
					req.Obsolete = func(context.Context) (bool, error) { return true, nil }
				case "unavailable business read":
					req.Obsolete = func(context.Context) (bool, error) { return false, fault }
				case "deadline from sender":
					sender := m.Sender("expired")
					sender.Deadline = func() time.Time { return time.Now().Add(-time.Second) }
					if err := sender.Submit(t.Context(), ExecutionRequest{To: req.To}); !errors.Is(err, context.DeadlineExceeded) || sender.Busy() {
						t.Fatal(err)
					}
					return
				}
				r := m.Send(t.Context(), req)
				if r.Err == nil || r.Uncertain() || len(chain.attempts()) != 0 {
					t.Fatalf("invalid signing evidence: %+v", r)
				}
				switch mode {
				case "initial nonce error", "initial pending error", "recheck mined error", "recheck pending error", "signer error", "unavailable business read":
					if !errors.Is(r.Err, fault) {
						t.Fatal(r.Err)
					}
				case "obsolete":
					if !errors.Is(r.Err, ErrRequestObsolete) {
						t.Fatal(r.Err)
					}
				case "mined changed":
					if !errors.Is(r.Err, ErrNonceConsumed) {
						t.Fatal(r.Err)
					}
				}
			})
		})
	}
}

type unavailableQuote struct {
	*practicalChain
	head              *types.Header
	headErr, errorFee error
	history           *ethereum.FeeHistory
	gas               uint64
}

func (b unavailableQuote) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return b.head, b.headErr
}
func (b unavailableQuote) FeeHistory(context.Context, uint64, *big.Int, []float64) (*ethereum.FeeHistory, error) {
	return b.history, b.errorFee
}
func (b unavailableQuote) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) {
	return b.gas, nil
}

func TestUnusableGasAndFeeEvidenceCannotCreateAQuote(t *testing.T) {
	for _, mode := range []string{"fee RPC", "head RPC", "absent head", "bad policy", "missing base", "margin overflow", "round up", "ceiling"} {
		t.Run(mode, func(t *testing.T) {
			chain := newPracticalChain()
			b := unavailableQuote{practicalChain: chain, head: types.CopyHeader(chain.headers[0]), gas: 21001, history: &ethereum.FeeHistory{Reward: [][]*big.Int{{big.NewInt(1)}}}}
			cfg := Config{MaxFeeGwei: 99}
			req := Request{To: common.Address{1}}
			fault := errors.New("RPC error")
			switch mode {
			case "fee RPC":
				b.errorFee = fault
			case "head RPC":
				b.headErr = fault
			case "absent head":
				b.head = nil
			case "bad policy":
				req.FeeHistoryPolicy = FeeHistoryPolicy{BlockCount: 1, RewardPercentile: 101}
			case "missing base":
				req.FeeHistoryPolicy = FeeHistoryPolicy{BlockCount: 1, MaxPriorityFeeWei: 2}
			case "margin overflow":
				cfg.MaxGas = math.MaxUint64
				b.head.GasLimit = math.MaxUint64
				b.gas = math.MaxUint64
			case "ceiling":
				cfg.MaxFeeGwei = 22
			}
			m, err := New(b, practicalSigning(t, "1"), big.NewInt(1), cfg, logr.Discard())
			if err != nil {
				t.Fatal(err)
			}
			if mode == "ceiling" {
				n, err := m.MaxFeePerGas(t.Context())
				if err != nil || n.Cmp(m.feeLimit) != 0 {
					t.Fatal(n, err)
				}
				return
			}
			gas, _, _, _, err := m.quote(t.Context(), req, fees{})
			if mode == "round up" {
				if err != nil || gas != 23102 {
					t.Fatal(gas, err)
				}
				return
			}
			if err == nil || gas != 0 {
				t.Fatal(gas, err)
			}
			if b.headErr != nil || b.errorFee != nil {
				if !errors.Is(err, fault) {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestWorkerUsesOneSigningLoopAndRechecksBusinessValidity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		s := &practicalSigner{Signer: practicalSigning(t, "1")}
		m := practicalManager(t, chain, s, 0)
		synctest.Wait()
		// Repeated host starts must return without another consumer or a second stop.
		m.Start(t.Context())
		checks := 0
		req := Request{To: common.Address{1}, Obsolete: func(context.Context) (bool, error) { checks++; return checks > 1, nil }}
		r := m.Send(t.Context(), req)
		if !errors.Is(r.Err, ErrRequestObsolete) || r.Uncertain() || checks != 2 || s.calls.Load() != 0 {
			t.Fatal(checks, r.Err)
		}
	})
}

func TestUntypedTransportFailureKeepsTheBroadcastFeeFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		fault := errors.New("connection interrupted after send")
		m := practicalManagerConfig(t, failedBroadcastBackend{chain, fault}, practicalSigning(t, "1"), Config{MaxFeeGwei: 100, PollInterval: time.Second})
		s := m.Sender("test")
		if err := s.Submit(t.Context(), ExecutionRequest{To: common.Address{1}}); err != nil {
			t.Fatal(err)
		}
		tx := practicalAttempt(t, chain, 1)
		synctest.Wait()
		if result, err := s.Poll(t.Context()); !errors.Is(err, fault) || result != nil || !s.Busy() {
			t.Fatal(err)
		}
		m.mu.Lock()
		floor := m.floor
		m.mu.Unlock()
		if floor.cap.Cmp(tx.GasFeeCap()) != 0 || floor.tip.Cmp(tx.GasTipCap()) != 0 {
			t.Fatal("ambiguous broadcast lost replacement fee floor")
		}
		chain.mine(tx, 1, 0)
		if result := practicalExecution(t, s); result.Hash != tx.Hash() {
			t.Fatal(result)
		}
	})
}
