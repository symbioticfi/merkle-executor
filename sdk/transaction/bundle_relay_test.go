package transaction

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-logr/logr/funcr"
)

const builderACK = `"0x0100000000000000000000000000000000000000000000000000000000000000"`

type builderTestTransport func(*http.Request) (*http.Response, error)

func (f builderTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type builderTestCall struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
	*http.Request
	body []byte
}

func builderFixture(t *testing.T, r *BundleRouter, handle func(builderTestCall) string) {
	t.Helper()
	r.client.Transport = builderTestTransport(func(req *http.Request) (*http.Response, error) {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		call := builderTestCall{Request: req, body: body}
		if err := json.Unmarshal(body, &call); err != nil {
			return nil, err
		}
		result := handle(call)
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		reply := `{"jsonrpc":"2.0","id":1,"result":` + result + `}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
}

func builderParam[T any](t *testing.T, c builderTestCall) T {
	t.Helper()
	var value T
	if len(c.Params) != 1 || json.Unmarshal(c.Params[0], &value) != nil {
		t.Fatalf("invalid %s params: %s", c.Method, c.body)
	}
	return value
}

func receiveDelivery[T any](t *testing.T, calls <-chan T) T {
	t.Helper()
	select {
	case c := <-calls:
		return c
	case <-time.After(2 * time.Second):
		t.Fatal("missing builder delivery")
		var zero T
		return zero
	}
}

func builderTransaction(t *testing.T, key *ecdsa.PrivateKey, nonce uint64, tip int64) *types.Transaction {
	t.Helper()
	chainID := big.NewInt(1)
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{
		ChainID: chainID, To: &common.Address{2}, Gas: 21_000, GasFeeCap: big.NewInt(100), GasTipCap: big.NewInt(tip), Nonce: nonce,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestBuilderRoutesReceiveIdenticalSignedBytes(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	router, err := NewBundleRouter(1, []string{"https://a.invalid", "https://b.invalid"}, hexutil.Encode(crypto.FromECDSA(key)))
	if err != nil {
		t.Fatal(err)
	}
	calls, release := make(chan builderTestCall, 2), make(chan struct{})
	builderFixture(t, router, func(c builderTestCall) string {
		if c.URL.Host == "b.invalid" {
			<-release
			if c.Context().Err() != nil {
				return builderACK
			}
		}
		calls <- c
		return builderACK
	})
	txs := []*types.Transaction{builderTransaction(t, key, 0, 1), builderTransaction(t, key, 1, 1)}
	expected, err := router.rawTransactions(txs)
	if err != nil {
		t.Fatal(err)
	}
	target := BundleTarget{BlockNumber: 20, Latest: time.Now().Add(5 * time.Second)}
	ctx, cancel := context.WithCancel(t.Context())
	err = router.Broadcast(ctx, txs, target)
	cancel()
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"a.invalid", "b.invalid"} {
		c := receiveDelivery(t, calls)
		p := builderParam[relayBundle](t, c)
		if c.URL.Host != host || c.Method != "eth_sendBundle" || p.BlockNumber != "0x14" ||
			p.MaxTimestamp != target.Latest.Unix() || !slices.Equal(p.Transactions, expected) {
			t.Fatalf("builder %s did not receive the requested bundle after caller release: %+v", host, p)
		}
		value := strings.TrimPrefix(c.Header.Get("X-Flashbots-Signature"), crypto.PubkeyToAddress(key.PublicKey).Hex()+":")
		sig, err := hexutil.Decode(value)
		if err != nil || len(sig) != 65 {
			t.Fatalf("invalid header signature: %v", err)
		}
		sig[64] -= 27
		pub, err := crypto.SigToPub(accounts.TextHash([]byte(crypto.Keccak256Hash(c.body).Hex())), sig)
		if err != nil || !pub.Equal(&key.PublicKey) {
			t.Fatalf("invalid header signer: %v", err)
		}
	}
}

func TestBundleDeliveryLogsTargetAndAcknowledgment(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	tx := builderTransaction(t, key, 4, 1)
	for _, tc := range []struct{ response, outcome string }{
		{builderACK, "acknowledged"},
		{"null", "unacknowledged"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			router, err := NewBundleRouter(1, []string{"https://builder.invalid"}, "")
			if err != nil {
				t.Fatal(err)
			}
			builderFixture(t, router, func(builderTestCall) string { return tc.response })
			var logged string
			manager := &Manager{cfg: Config{BundleRouter: router}, log: funcr.NewJSON(func(line string) { logged = line }, funcr.Options{})}
			target := BundleTarget{BlockNumber: 102, Latest: time.Now().Add(time.Second)}
			err = manager.broadcast(t.Context(), tx, Request{Solver: "solver", Label: "sign", Bundle: target}, "initial", false)
			if (err == nil) != (tc.outcome == "acknowledged") {
				t.Fatalf("unexpected relay result: %v", err)
			}
			var fields struct {
				Hash        string `json:"hash"`
				TargetBlock uint64 `json:"targetBlock"`
				Outcome     string `json:"outcome"`
			}
			if err := json.Unmarshal([]byte(logged), &fields); err != nil || fields.Hash != tx.Hash().Hex() || fields.TargetBlock != 102 || fields.Outcome != tc.outcome {
				t.Fatalf("missing delivery evidence for %s: %s", tc.outcome, logged)
			}
		})
	}
}
