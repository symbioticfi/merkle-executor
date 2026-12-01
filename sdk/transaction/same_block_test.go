package transaction

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
)

type fundedForOne struct{ *practicalChain }

func (fundedForOne) TransactionSenderBalanceAt(context.Context, common.Address, *big.Int) (*big.Int, error) {
	return big.NewInt(1_300_000_000_000_000), nil
}

func testPreparedPair(t *testing.T, m *Manager, cutoff, deadline time.Time) []<-chan Result {
	t.Helper()
	results, err := m.SendPreparedGroup(t.Context(), func(context.Context) ([]Request, time.Time, error) {
		return []Request{
			{To: common.Address{1}, Deadline: deadline, ConfirmAtInclusion: true},
			{To: common.Address{2}, Deadline: deadline, ConfirmAtInclusion: true},
		}, cutoff, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return results
}

func TestPreparedGroupRequiresCombinedFunding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		manager := practicalManagerConfig(t, fundedForOne{chain}, practicalSigning(t, "1"), Config{MaxFeeGwei: 100})
		deadline := time.Now().Add(12 * time.Second)
		results := testPreparedPair(t, manager, deadline, deadline)
		for _, result := range results {
			if got := <-result; got.Err == nil || !strings.Contains(got.Err.Error(), "insufficient transaction funding") || got.Uncertain() {
				t.Fatalf("unfunded group reached signing: %+v", got)
			}
		}
		if len(chain.attempts()) != 0 {
			t.Fatal("unfunded group reached broadcast")
		}
		outcome, admitted := manager.SendAsync(t.Context(), Request{To: common.Address{1}})
		if !admitted {
			t.Fatal("single transaction was not admitted")
		}
		tx := practicalAttempt(t, chain, 1)
		chain.mine(tx, types.ReceiptStatusSuccessful, 0)
		if got := <-outcome; !got.Included() {
			t.Fatalf("balance must cover a single transaction: %+v", got)
		}
	})
}

func TestPreparedGroupUsesConsecutiveNoncesAndIndividualReceipts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		manager := practicalManager(t, chain, practicalSigning(t, "1"), 1)
		slot := time.Now().Add(12 * time.Second)
		results := testPreparedPair(t, manager, slot, slot.Add(5*time.Second))
		first := practicalAttempt(t, chain, 1)
		second := practicalAttempt(t, chain, 2)
		if first.Hash() == second.Hash() || first.Nonce()+1 != second.Nonce() {
			t.Fatalf("expected consecutive transactions, got %d and %d", first.Nonce(), second.Nonce())
		}
		time.Sleep(time.Until(slot))
		chain.mu.Lock()
		header := chain.advanceLocked("")
		chain.receipts[second.Hash()] = &types.Receipt{
			TxHash: second.Hash(), Status: types.ReceiptStatusFailed, BlockNumber: new(big.Int).Set(header.Number), BlockHash: header.Hash(),
			GasUsed: 21_000, EffectiveGasPrice: big.NewInt(21e9), TransactionIndex: 1,
		}
		chain.nonce = second.Nonce() + 1
		chain.mu.Unlock()
		if res := <-results[1]; !res.Reverted() || res.Hash != second.Hash() || res.Receipt.BlockHash != header.Hash() {
			t.Fatalf("later revert was blocked on the earlier receipt: %+v", res)
		}
		chain.mu.Lock()
		chain.receipts[first.Hash()] = &types.Receipt{
			TxHash: first.Hash(), Status: types.ReceiptStatusSuccessful, BlockNumber: new(big.Int).Set(header.Number), BlockHash: header.Hash(),
			GasUsed: 21_000, EffectiveGasPrice: big.NewInt(21e9),
		}
		chain.mu.Unlock()
		if res := <-results[0]; !res.Included() || res.Reverted() || res.Hash != first.Hash() || res.Receipt.BlockHash != header.Hash() {
			t.Fatalf("wrong earlier receipt: %+v", res)
		}
	})
}

func TestPreparedGroupExpiryRetainsBothNonces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		manager := practicalManager(t, chain, practicalSigning(t, "1"), 0)
		deadline := time.Now().Add(2 * time.Second)
		results := testPreparedPair(t, manager, deadline, deadline)
		original := practicalAttempt(t, chain, 1)
		tail := practicalAttempt(t, chain, 2)
		for i, hash := range []common.Hash{original.Hash(), tail.Hash()} {
			if res := <-results[i]; !res.Uncertain() || res.Hash != hash {
				t.Fatalf("expiry discarded signed ownership: %+v", res)
			}
		}
		outcome, admitted := manager.SendAsync(t.Context(), Request{To: common.Address{3}})
		if !admitted {
			t.Fatal("replacement was not admitted")
		}
		replacement := practicalAttempt(t, chain, 3)
		if replacement.Nonce() != original.Nonce() || replacement.Hash() == original.Hash() {
			t.Fatalf("replacement must occupy the leading nonce, got %d", replacement.Nonce())
		}
		chain.mine(replacement, types.ReceiptStatusSuccessful, 0)
		if res := <-outcome; res.Hash != replacement.Hash() || !res.Included() {
			t.Fatalf("replacement did not get its own receipt: %+v", res)
		}
		chain.mine(tail, types.ReceiptStatusSuccessful, 0)
		outcome, admitted = manager.SendAsync(t.Context(), Request{To: common.Address{4}})
		if !admitted {
			t.Fatal("fresh work was not admitted")
		}
		fresh := practicalAttempt(t, chain, 4)
		if fresh.Nonce() != tail.Nonce()+1 {
			t.Fatalf("fresh work reused a retained nonce: got %d", fresh.Nonce())
		}
		chain.mine(fresh, types.ReceiptStatusSuccessful, 0)
		if res := <-outcome; res.Hash != fresh.Hash() || !res.Included() {
			t.Fatalf("fresh work did not get its own receipt: %+v", res)
		}
	})
}

func TestExecutionTicketsTrackEachReceiptPastDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := newPracticalChain()
		manager := practicalManager(t, chain, practicalSigning(t, "1"), 0)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		deadline := time.Now().Add(2 * time.Second)
		tickets, err := manager.Sender("rfq").SubmitGroup(ctx, []ExecutionRequest{
			{To: common.Address{1}, Deadline: deadline},
			{To: common.Address{2}, Deadline: deadline},
		})
		if err != nil || len(tickets) != 2 {
			t.Fatalf("submit group: %v, tickets=%d", err, len(tickets))
		}
		first, second := practicalAttempt(t, chain, 1), practicalAttempt(t, chain, 2)
		time.Sleep(3 * time.Second)
		chain.mine(first, types.ReceiptStatusFailed, 0)
		for i, tx := range []*types.Transaction{first, second} {
			for {
				result, err := tickets[i].Poll(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if result != nil {
					if result.Hash != tx.Hash() || result.Reverted != (i == 0) {
						t.Fatalf("wrong ticket result: %+v", result)
					}
					break
				}
				time.Sleep(time.Second)
			}
			if i == 0 {
				if !tickets[1].Busy() {
					t.Fatal("settling one ticket released its sibling")
				}
				chain.mine(second, types.ReceiptStatusSuccessful, 0)
			}
		}
	})
}

func TestDroppedBundleReleasesExecutionTicketsAfterConfirmation(t *testing.T) {
	for _, consumed := range []bool{false, true} {
		name := "unused nonce"
		if consumed {
			name = "missing receipt for consumed nonce"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chain := newPracticalChain()
				router, err := NewBundleRouter(1, []string{"https://builder.invalid"}, "")
				if err != nil {
					t.Fatal(err)
				}
				bundles := make(chan relayBundle, 4)
				builderFixture(t, router, func(call builderTestCall) string {
					if call.Method == "eth_sendBundle" {
						bundles <- builderParam[relayBundle](t, call)
					}
					return builderACK
				})
				m := practicalManagerConfig(t, chain, practicalSigning(t, "1"), Config{
					MaxFeeGwei: 100, Confirmations: 2, PollInterval: time.Second, BundleRouter: router,
				})
				sender := m.Sender("rfq")
				deadline := time.Now().Add(2 * time.Second)
				tickets, err := sender.SubmitGroup(t.Context(), []ExecutionRequest{
					{To: common.Address{1}, Deadline: deadline},
					{To: common.Address{2}, Deadline: deadline},
				})
				if err != nil || len(tickets) != 2 {
					t.Fatalf("submit group: %v, tickets=%d", err, len(tickets))
				}
				bundle := receiveDelivery(t, bundles)
				if bundle.BlockNumber != "0x1" || len(bundle.Transactions) != 2 {
					t.Fatalf("unexpected first bundle: %+v", bundle)
				}

				time.Sleep(3 * time.Second)
				synctest.Wait()
				chain.mu.Lock()
				chain.advanceLocked("")
				chain.advanceLocked("")
				chain.mu.Unlock()
				time.Sleep(2 * time.Second)
				synctest.Wait()
				for _, ticket := range tickets {
					if _, err := ticket.Poll(t.Context()); !ticket.Busy() || errors.Is(err, ErrBundleExpired) {
						t.Fatalf("released before the target reached confirmation depth: %v", err)
					}
				}

				chain.mu.Lock()
				chain.advanceLocked("")
				if consumed {
					chain.nonce++
				}
				chain.mu.Unlock()
				time.Sleep(2 * time.Second)
				synctest.Wait()

				for _, ticket := range tickets {
					result, err := ticket.Poll(t.Context())
					if consumed {
						if !ticket.Busy() || errors.Is(err, ErrBundleExpired) {
							t.Fatalf("released a consumed nonce without a receipt: %v", err)
						}
					} else if result != nil || ticket.Busy() || !errors.Is(err, ErrBundleExpired) {
						t.Fatalf("dropped bundle did not settle: result=%v err=%v", result, err)
					}
				}
				if consumed {
					return
				}

				deadline = time.Now().Add(2 * time.Second)
				tickets, err = sender.SubmitGroup(t.Context(), []ExecutionRequest{
					{To: common.Address{3}, Deadline: deadline},
					{To: common.Address{4}, Deadline: deadline},
				})
				if err != nil || len(tickets) != 2 || !tickets[0].Signed() || !tickets[1].Signed() {
					t.Fatalf("fresh group failed to sign: %v", err)
				}
				fresh := receiveDelivery(t, bundles)
				for i, raw := range fresh.Transactions {
					var tx types.Transaction
					if err := tx.UnmarshalBinary(hexutil.MustDecode(raw)); err != nil {
						t.Fatal(err)
					}
					if tx.Nonce() != uint64(i) || *tx.To() != (common.Address{byte(i + 3)}) {
						t.Fatalf("fresh bundle has incorrect transaction %d: nonce=%d to=%v", i, tx.Nonce(), tx.To())
					}
				}
				if len(fresh.Transactions) != 2 {
					t.Fatalf("fresh bundle has %d transactions", len(fresh.Transactions))
				}
			})
		})
	}
}
