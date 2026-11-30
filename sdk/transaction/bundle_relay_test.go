package transaction

import (
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestBuilderRoutesReceiveIdenticalSignedBytes(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := common.Address{2}
	chainID := big.NewInt(1)
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{
		ChainID: chainID, To: &to, Gas: 21_000, GasFeeCap: big.NewInt(100),
	})
	if err != nil {
		t.Fatal(err)
	}
	target := BundleTarget{BlockNumber: 20, Latest: time.Now().Add(5 * time.Second)}
	seen := make(chan string, 2)
	releaseSlow := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/b" {
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
				return
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req struct {
			Method string         `json:"method"`
			Params [1]relayBundle `json:"params"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Error(err)
			return
		}
		encoded, err := tx.MarshalBinary()
		if err != nil || req.Method != "eth_sendBundle" || req.Params[0].BlockNumber != "0x14" ||
			req.Params[0].MaxTimestamp != target.Latest.Unix() || len(req.Params[0].Transactions) != 1 ||
			req.Params[0].Transactions[0] != hexutil.Encode(encoded) {
			t.Errorf("wrong target or transaction: %+v", req)
			return
		}
		address, value, _ := strings.Cut(r.Header.Get("X-Flashbots-Signature"), ":")
		sig, err := hexutil.Decode(value)
		if err != nil || len(sig) != 65 {
			t.Errorf("invalid header signature: %v", err)
			return
		}
		sig[64] -= 27
		pub, err := crypto.SigToPub(accounts.TextHash([]byte(crypto.Keccak256Hash(body).Hex())), sig)
		if err != nil || crypto.PubkeyToAddress(*pub).Hex() != address {
			t.Errorf("invalid header signer: %v", err)
			return
		}
		seen <- r.URL.Path
		ack := (common.Hash{12}).Hex()
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"bundleHash":"` + ack + `"}}`))
	})
	relay := httptest.NewServer(handler)
	defer relay.Close()
	send, err := NewBundleBroadcaster([]string{relay.URL + "/a", relay.URL + "/b"}, hexutil.Encode(crypto.FromECDSA(key)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	err = send(ctx, tx, target)
	cancel()
	close(releaseSlow)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case <-seen:
		case <-time.After(time.Second):
			t.Fatal("builder did not receive the bundle")
		}
	}
}
