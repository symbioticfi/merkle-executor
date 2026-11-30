package transaction

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
)

func TestBatchQueueWaitsForTheSigningLaneAndSharesTheReceipt(t *testing.T) {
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

		type answer struct {
			out BatchResult[byte]
			err error
		}
		answers := make(chan answer, 2)
		for _, item := range []byte{3, 4} {
			go func() {
				out, err := queue.Send(ctx, item)
				answers <- answer{out, err}
			}()
		}
		synctest.Wait()
		if windows.Load() != 0 {
			t.Fatal("prepared a batch while the earlier nonce was active")
		}
		chain.mine(first, types.ReceiptStatusSuccessful, 0)
		<-earlier
		batch := practicalAttempt(t, chain, 2)
		if values := batch.Data(); len(values) != 2 || values[0]+values[1] != 7 {
			t.Fatalf("expected both live entries in the transaction, got %v", values)
		}
		chain.mine(batch, types.ReceiptStatusSuccessful, 0)
		var values byte
		for range 2 {
			result := <-answers
			if result.err != nil || !result.out.Transaction.Included() || result.out.Transaction.Hash != batch.Hash() {
				t.Fatalf("entry did not inherit the batch receipt: %+v", result)
			}
			values += result.out.Value
		}
		if values != 7 || windows.Load() != 1 {
			t.Fatalf("entries=%d windows=%d", values, windows.Load())
		}
	})
}
