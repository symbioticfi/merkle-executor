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
