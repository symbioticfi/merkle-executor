package transaction

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type optimizedChain struct{ *practicalChain }

func (optimizedChain) OptimizedAccessList(context.Context, ethereum.CallMsg, *types.Header) types.AccessList {
	return types.AccessList{{Address: common.Address{1}, StorageKeys: []common.Hash{{2}}}}
}

func (optimizedChain) EstimateGas(_ context.Context, msg ethereum.CallMsg) (uint64, error) {
	if len(msg.AccessList) != 0 {
		return 22_000, nil
	}
	return 25_000, nil
}

func TestQuoteUsesAccessListOnlyWhenRequested(t *testing.T) {
	backend := optimizedChain{newPracticalChain()}
	m := Manager{backend: backend, cfg: Config{MaxGas: 50_000}, signer: practicalSigning(t, "1"), feeLimit: big.NewInt(100e9)}
	for _, tc := range []struct {
		optimize bool
		gas      uint64
		entries  int
	}{{false, 27_500, 0}, {true, 24_200, 1}} {
		gas, _, _, list, err := m.quote(t.Context(), Request{To: common.Address{9}, OptimizeAccessList: tc.optimize}, fees{})
		if err != nil || gas != tc.gas || len(list) != tc.entries {
			t.Fatalf("optimize=%t: gas %d, entries %d, err %v", tc.optimize, gas, len(list), err)
		}
	}
}

func TestBroadcastSendsSameTransactionToBundleAndPrimary(t *testing.T) {
	backend := newPracticalChain()
	to := common.Address{1}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(1), To: &to})
	target := BundleTarget{BlockNumber: 12, Latest: time.Now().Add(time.Second)}
	bundles := make(chan struct {
		hash common.Hash
		aim  BundleTarget
	}, 1)
	m, _ := startAdmissionManager(t, backend, Config{MaxFeeGwei: 100, BroadcastBundle: func(_ context.Context, sent *types.Transaction, aim BundleTarget) error {
		bundles <- struct {
			hash common.Hash
			aim  BundleTarget
		}{sent.Hash(), aim}
		return nil
	}})
	if err := m.broadcast(t.Context(), tx, Request{Bundle: target}, "initial"); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-bundles:
		if b.hash != tx.Hash() || b.aim != target {
			t.Fatalf("wrong bundle: %+v", b)
		}
	case <-time.After(time.Second):
		t.Fatal("bundle was not sent")
	}
	if got := practicalAttempt(t, backend, 1); got.Hash() != tx.Hash() {
		t.Fatal("primary did not receive the same transaction")
	}
}

func TestManagerTargetsNextBlockForSingleAndGroupedExecutions(t *testing.T) {
	for _, size := range []int{1, 2} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			payloads := make(chan relayBundle, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var rpc struct {
					Method string         `json:"method"`
					Params [1]relayBundle `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
					t.Error(err)
					return
				}
				if rpc.Method == "web3_clientVersion" {
					writeBuilderReply(w, `"mock-builder"`)
					return
				}
				payloads <- rpc.Params[0]
				writeBuilderReply(w, `"0x0100000000000000000000000000000000000000000000000000000000000000"`)
			}))
			defer server.Close()
			router, err := NewBundleRouter(1, []string{server.URL}, "")
			if err != nil {
				t.Fatal(err)
			}
			chain := newPracticalChain()
			manager, _ := startAdmissionManager(t, chain, Config{MaxFeeGwei: 100, BundleRouter: router})
			requests := make([]ExecutionRequest, size)
			for i := range requests {
				requests[i].To = common.Address{byte(i + 1)}
			}
			sender := manager.Sender("test")
			if size == 1 {
				err = sender.Submit(t.Context(), requests[0])
			} else {
				_, err = sender.SubmitGroup(t.Context(), requests)
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-payloads:
				if b.BlockNumber != "0x1" || len(b.Transactions) != size {
					t.Fatalf("wrong automatic bundle target: %+v", b)
				}
				for i, raw := range b.Transactions {
					tx := practicalAttempt(t, chain, i+1)
					expected, err := tx.MarshalBinary()
					if err != nil || raw != hexutil.Encode(expected) {
						t.Fatalf("primary and builder transaction %d differ: %v", i, err)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("no automatic bundle")
			}
		})
	}
}
