package transaction

import (
	"bytes"
	"context"
	"math/big"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
)

func TestBatchQueueExpiresWithoutPreparingWhileTheLaneIsOccupied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		manager := practicalManager(t, chain, practicalSigning(t, "1"), 0)
		earlier, admitted := manager.SendAsync(t.Context(), Request{To: common.Address{1}})
		if !admitted {
			t.Fatal("initial transaction was not admitted")
		}
		first := practicalAttempt(t, chain, 1)
		var windows atomic.Int32
		queue := NewBatchQueue(manager, 4, 2, func(context.Context) (BatchWindow[byte, byte], error) {
			windows.Add(1)
			cutoff := time.Now().Add(time.Second)
			return BatchWindow[byte, byte]{
				SubmitBy: cutoff, BatchBy: cutoff,
				Prepare: func(_ context.Context, value byte) (byte, error) { return value, nil },
				Build: func(_ context.Context, values []byte) (Request, error) {
					return Request{To: common.Address{2}, Data: values}, nil
				},
			}, nil
		})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go queue.Run(ctx)
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := queue.Send(short, 9); !errors.Is(err, context.DeadlineExceeded) || windows.Load() != 0 {
			t.Fatalf("expired queue entry ran preparation: count=%d err=%v", windows.Load(), err)
		}

		chain.mine(first, types.ReceiptStatusSuccessful, 0)
		<-earlier
	})
}

func TestBatchQueueAttributesReceiptsAndReleasesPreparedMembers(t *testing.T) {
	for _, mode := range []string{"confirmed", "reverted", "unsigned", "unconfirmed"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				chain := newPracticalChain()
				if mode == "unsigned" {
					chain.funding = func(context.Context) error { return errors.New("funding unavailable") }
				}
				manager := practicalManager(t, chain, practicalSigning(t, "1"), 0)
				var released []byte
				queue := NewBatchQueue(manager, 3, 3, func(context.Context) (BatchWindow[byte, byte], error) {
					cutoff := time.Now().Add(time.Second)
					return BatchWindow[byte, byte]{
						SubmitBy: cutoff, BatchBy: cutoff,
						Prepare: func(_ context.Context, job byte) (byte, error) { return job + 10, nil },
						Build: func(_ context.Context, values []byte) (Request, error) {
							if len(values) > 2 {
								return Request{}, errors.New("at most two members per envelope")
							}
							return Request{To: common.Address{2}, Data: bytes.Clone(values), Deadline: cutoff.Add(8 * time.Second)}, nil
						},
						Release: func(value byte) { released = append(released, value) },
					}, nil
				})
				// Enqueue through Send in a known order before the host starts Run.
				results := make([]chan batchReply[byte], 3)
				for i := range results {
					results[i] = make(chan batchReply[byte], 1)
					go func() {
						result, err := queue.Send(ctx, byte(i))
						results[i] <- batchReply[byte]{result: result, err: err}
					}()
					synctest.Wait()
				}
				go queue.Run(ctx)
				if mode != "unsigned" {
					first, second := practicalAttempt(t, chain, 1), practicalAttempt(t, chain, 2)
					if !bytes.Equal(first.Data(), []byte{10, 11}) || !bytes.Equal(second.Data(), []byte{12}) || second.Nonce() != first.Nonce()+1 {
						t.Fatal("queue lost ordering or combined incompatible members")
					}
					if mode != "unconfirmed" {
						status := uint64(types.ReceiptStatusSuccessful)
						if mode == "reverted" {
							status = types.ReceiptStatusFailed
						}
						chain.mine(first, status, 0)
						chain.mine(second, types.ReceiptStatusSuccessful, 0)
					}
				}
				for i, done := range results {
					reply := <-done
					tx := reply.result.Transaction
					if reply.err != nil || reply.result.Value != byte(i+10) {
						t.Fatalf("job %d result %+v: %v", i, reply.result, reply.err)
					}
					switch mode {
					case "unsigned":
						if tx.Err == nil || tx.Uncertain() || tx.Included() {
							t.Fatalf("unsigned result %+v", tx)
						}
					case "unconfirmed":
						if !tx.Uncertain() || tx.Included() {
							t.Fatalf("unconfirmed result %+v", tx)
						}
					default:
						want := chain.attempts()[i/2]
						if !tx.Included() || tx.Receipt.TxHash != want.Hash() || tx.Reverted() != (mode == "reverted" && i < 2) {
							t.Fatalf("job %d credited a different envelope: %+v", i, tx)
						}
					}
				}
				slices.Sort(released)
				var want []byte
				if mode == "reverted" {
					want = []byte{10, 11}
				}
				if mode == "unsigned" {
					want = []byte{10, 11, 12}
				}
				if !slices.Equal(released, want) {
					t.Fatalf("released %v want %v", released, want)
				}
				if mode == "unsigned" && len(chain.attempts()) != 0 {
					t.Fatal("broadcast after preflight failed")
				}
			})
		})
	}
}

func TestBatchQueueAdmissionReleasesOnlyPreparedJobs(t *testing.T) {
	for _, mode := range []string{"open", "invalid window", "job deadline", "prepare", "build"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chain := newPracticalChain()
				manager := practicalManager(t, chain, practicalSigning(t, "1"), 0)
				expected := errors.New("test admission failure")
				releases := 0
				queue := NewBatchQueue(manager, 1, 1, func(context.Context) (BatchWindow[int, int], error) {
					cutoff := time.Now().Add(time.Minute)
					window := BatchWindow[int, int]{SubmitBy: cutoff, BatchBy: cutoff, Prepare: func(_ context.Context, job int) (int, error) {
						if mode == "prepare" {
							return 0, expected
						}
						return job, nil
					}, Build: func(context.Context, []int) (Request, error) { return Request{}, expected },
						Release: func(int) { releases++ },
					}
					switch mode {
					case "open":
						return window, expected
					case "invalid window":
						window.BatchBy = cutoff.Add(time.Second)
					}
					return window, nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go queue.Run(ctx)
				job := ctx
				if mode == "job deadline" {
					var cancelJob context.CancelFunc
					job, cancelJob = context.WithTimeout(ctx, time.Second)
					defer cancelJob()
				}
				_, err := queue.Send(job, 7)
				if err == nil || len(chain.attempts()) != 0 || !manager.LaneReady() || (releases == 1) != (mode == "build") {
					t.Fatalf("err=%v releases=%d laneReady=%t", err, releases, manager.LaneReady())
				}
				if mode == "job deadline" && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("wrong deadline error: %v", err)
				}
				if (mode == "open" || mode == "prepare" || mode == "build") && !errors.Is(err, expected) {
					t.Fatalf("wrong admission error: %v", err)
				}
			})
		})
	}
}

func TestBatchQueueDefersIncompatibleMemberToNextWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		manager := practicalManager(t, chain, practicalSigning(t, "1"), 0)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		short, end := context.WithTimeout(ctx, 500*time.Millisecond)
		defer end()
		var windows, prepared, released []byte
		queue := NewBatchQueue(manager, 3, 3, func(context.Context) (BatchWindow[byte, byte], error) {
			n := byte(len(windows) + 1)
			windows = append(windows, n)
			cutoff := time.Now().Add(time.Second)
			return BatchWindow[byte, byte]{SubmitBy: cutoff, BatchBy: cutoff,
				Prepare: func(_ context.Context, value byte) (byte, error) {
					prepared = append(prepared, value)
					return value, nil
				},
				Build: func(_ context.Context, values []byte) (Request, error) {
					if n == 1 && slices.Contains(values, byte(3)) {
						return Request{}, errors.New("item cannot settle in this window")
					}
					return Request{To: common.Address{2}, Data: bytes.Clone(values), Deadline: cutoff.Add(time.Minute)}, nil
				}, Release: func(value byte) { released = append(released, value) },
			}, nil
		})
		replies := make([]chan batchReply[byte], 3)
		for i, job := range []context.Context{ctx, short, ctx} {
			replies[i] = make(chan batchReply[byte], 1)
			go func() {
				result, err := queue.Send(job, byte(i+1))
				replies[i] <- batchReply[byte]{result: result, err: err}
			}()
			synctest.Wait()
		}
		go queue.Run(ctx)
		first := practicalAttempt(t, chain, 1)
		if !bytes.Equal(first.Data(), []byte{1}) {
			t.Fatalf("unexpected first transaction %x", first.Data())
		}
		if reply := <-replies[1]; !errors.Is(reply.err, context.DeadlineExceeded) {
			t.Fatalf("short caller joined: %v", reply.err)
		}
		chain.mine(first, types.ReceiptStatusSuccessful, 0)
		next := practicalAttempt(t, chain, 2)
		if !bytes.Equal(next.Data(), []byte{3}) {
			t.Fatalf("deferred member lost its identity: %x", next.Data())
		}
		chain.mine(next, types.ReceiptStatusSuccessful, 0)
		for i, tx := range map[int]*types.Transaction{0: first, 2: next} {
			reply := <-replies[i]
			if reply.err != nil || !reply.result.Transaction.Included() || reply.result.Transaction.Hash != tx.Hash() {
				t.Fatalf("job %d result %+v error %v", i, reply.result, reply.err)
			}
		}
		if !slices.Equal(prepared, []byte{1, 3, 3}) || !slices.Equal(released, []byte{3}) || len(windows) != 2 {
			t.Fatalf("windows=%v prepared=%v released=%v", windows, prepared, released)
		}
	})
}

func TestPreparedGroupRejectsInvalidRequestsAndReleasesLane(t *testing.T) {
	for _, mode := range []string{"empty", "oversized", "missing cutoff", "missing confirmation deadline", "expired cutoff", "zero destination", "expired request", "invalid fee ceiling"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chain := newPracticalChain()
				m := practicalManager(t, chain, practicalSigning(t, "1"), 2)
				cutoff := time.Now().Add(time.Second)
				req := Request{To: common.Address{1}, Deadline: cutoff.Add(time.Minute)}
				requests := []Request{req, req}
				switch mode {
				case "empty":
					requests = nil
				case "oversized":
					requests = make([]Request, MaxExecutionGroup+1)
				case "missing cutoff":
					cutoff = time.Time{}
				case "missing confirmation deadline":
					requests[1].Deadline = time.Time{}
				case "expired cutoff":
					cutoff = time.Now().Add(-time.Millisecond)
				case "zero destination":
					requests[1].To = common.Address{}
				case "expired request":
					requests[1].Deadline = time.Now().Add(-time.Millisecond)
				case "invalid fee ceiling":
					requests[1].MaxFeePerGas = new(big.Int)
				}
				results, err := m.SendPreparedGroup(t.Context(), func(context.Context) ([]Request, time.Time, error) { return requests, cutoff, nil })
				if err == nil || results != nil || !m.LaneReady() || len(chain.attempts()) != 0 {
					t.Fatalf("partial group admission: results=%v err=%v laneReady=%v", results, err, m.LaneReady())
				}
			})
		})
	}
}

func TestBatchQueueRetriesAcrossMissedWindowsBeforeSigning(t *testing.T) {
	for _, phase := range []string{"opening", "preparation", "build", "pricing"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chain := newPracticalChain()
				signing := &practicalSigner{Signer: practicalSigning(t, "1")}
				manager := practicalManager(t, chain, signing, 0)
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				var windows, releases int
				if phase == "pricing" {
					chain.funding = func(ctx context.Context) error {
						if windows == 1 {
							<-ctx.Done()
							return ctx.Err()
						}
						return nil
					}
				}
				queue := NewBatchQueue(manager, 1, 1, func(context.Context) (BatchWindow[int, int], error) {
					windows++
					cutoff := time.Now().Add(time.Second)
					if phase == "opening" && windows == 1 {
						cutoff = time.Now()
					}
					return BatchWindow[int, int]{SubmitBy: cutoff, BatchBy: cutoff,
						Prepare: func(ctx context.Context, value int) (int, error) {
							if phase == "preparation" && windows == 1 {
								<-ctx.Done()
								return 0, ctx.Err()
							}
							return value, nil
						},
						Build: func(ctx context.Context, values []int) (Request, error) {
							if phase == "build" && windows == 1 {
								<-ctx.Done()
							}
							return Request{To: common.Address{1}, Data: []byte{byte(values[0])}}, nil
						},
						Release: func(value int) {
							if value != 17 {
								t.Errorf("released wrong member %d", value)
							}
							releases++
						},
					}, nil
				})
				go queue.Run(ctx)
				results := make(chan batchReply[int], 1)
				go func() { r, err := queue.Send(ctx, 17); results <- batchReply[int]{result: r, err: err} }()
				// The missed-window paths use a timer and one retry before signing.
				synctest.Wait()
				time.Sleep(2 * time.Second)
				tx := practicalAttempt(t, chain, 1)
				chain.mine(tx, types.ReceiptStatusSuccessful, 0)
				reply := <-results
				wantRelease := 0
				if phase == "build" || phase == "pricing" {
					wantRelease = 1
				}
				if reply.err != nil || reply.result.Transaction.Hash != tx.Hash() || reply.result.Value != 17 || windows != 2 || releases != wantRelease || signing.calls.Load() != 1 {
					t.Fatalf("lost or duplicated retry: windows=%d releases=%d signatures=%d reply=%+v", windows, releases, signing.calls.Load(), reply)
				}
			})
		})
	}
}

func TestStoppingQueueWhileWaitingForSignedOutcomeRetainsMember(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		m := practicalManager(t, chain, practicalSigning(t, "1"), 0)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		releases := 0
		q := NewBatchQueue(m, 1, 1, func(context.Context) (BatchWindow[int, int], error) {
			cutoff := time.Now().Add(time.Second)
			return BatchWindow[int, int]{SubmitBy: cutoff, BatchBy: cutoff,
				Prepare: func(_ context.Context, v int) (int, error) { return v, nil },
				Build:   func(context.Context, []int) (Request, error) { return Request{To: common.Address{2}}, nil },
				Release: func(int) { releases++ },
			}, nil
		})
		go q.Run(ctx)
		done := make(chan error, 1)
		go func() { _, err := q.Send(t.Context(), 42); done <- err }()
		first := practicalAttempt(t, chain, 1)
		stop()
		if err := <-done; !errors.Is(err, ErrStopped) || releases != 0 {
			t.Fatalf("stopped queue released signed member: %d, %v", releases, err)
		}
		chain.mine(first, types.ReceiptStatusSuccessful, 0)
	})
}
