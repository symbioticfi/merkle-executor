package transaction

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type privateTestTransport func(*http.Request) (*http.Response, error)

func (f privateTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPrivateRoutesOnlySendStandaloneTransactionsOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		requests int
		deadline bool
		fixed    bool
		private  bool
	}{
		{name: "standalone", requests: 1, private: true},
		{name: "deadline", requests: 1, deadline: true},
		{name: "fixed block", requests: 1, fixed: true},
		{name: "group", requests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, err := NewBundleRouter(1, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			router.routes = router.routes[:1]
			type rpcCall struct {
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
				Host   string            `json:"-"`
				Path   string            `json:"-"`
				Auth   string            `json:"-"`
			}
			calls := make(chan rpcCall, 16)
			router.client.Transport = privateTestTransport(func(r *http.Request) (*http.Response, error) {
				var call rpcCall
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					return nil, err
				}
				call.Host, call.Path, call.Auth = r.URL.Host, r.URL.Path, r.Header.Get("X-Flashbots-Signature")
				if call.Method != "web3_clientVersion" {
					calls <- call
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
					`{"jsonrpc":"2.0","id":1,"result":"0x0100000000000000000000000000000000000000000000000000000000000000"}`,
				))}, nil
			})
			backend := newPracticalChain()
			manager, _ := startAdmissionManager(t, backend, Config{MaxFeeGwei: 100, BundleRouter: router})
			requests := make([]ExecutionRequest, tc.requests)
			for i := range requests {
				requests[i].To = common.Address{byte(i + 1)}
				if tc.deadline {
					requests[i].Deadline = time.Now().Add(time.Minute)
				}
			}
			if tc.fixed {
				_, err = manager.sendPreparedGroup(t.Context(), true, func(context.Context) ([]Request, time.Time, error) {
					cutoff := time.Now().Add(time.Minute)
					return []Request{{To: requests[0].To, Bundle: BundleTarget{BlockNumber: 1, Latest: cutoff}}}, cutoff, nil
				})
			} else if tc.requests == 1 {
				err = manager.Sender("test").Submit(t.Context(), requests[0])
			} else {
				_, err = manager.Sender("test").SubmitGroup(t.Context(), requests)
			}
			if err != nil {
				t.Fatal(err)
			}
			receive := func() rpcCall {
				t.Helper()
				select {
				case call := <-calls:
					return call
				case <-time.After(2 * time.Second):
					t.Fatal("missing delivery attempt")
					return rpcCall{}
				}
			}
			initial := make(map[string]rpcCall)
			count := 1
			if tc.private {
				count = 3
			}
			for range count {
				call := receive()
				initial[call.Method] = call
			}
			var bundle relayBundle
			if call := initial["eth_sendBundle"]; len(call.Params) != 1 ||
				json.Unmarshal(call.Params[0], &bundle) != nil || bundle.BlockNumber != "0x1" || len(bundle.Transactions) != tc.requests {
				t.Fatalf("wrong initial bundle: %+v", bundle)
			}
			for i, raw := range bundle.Transactions {
				var tx types.Transaction
				message, err := hexutil.Decode(raw)
				if err != nil || tx.UnmarshalBinary(message) != nil || tx.Nonce() != uint64(i) || tx.To() == nil || *tx.To() != requests[i].To {
					t.Fatalf("wrong signed transaction at position %d", i)
				}
			}
			if tc.private {
				protect := initial["eth_sendPrivateTransaction"]
				var p privateTransaction
				if protect.Host != "relay.flashbots.net" || protect.Auth == "" || len(protect.Params) != 1 ||
					json.Unmarshal(protect.Params[0], &p) != nil || p.MaxBlockNumber != "0x2" || p.Tx != bundle.Transactions[0] || !p.Preferences.Fast {
					t.Fatalf("unexpected Flashbots private request: %+v", p)
				}
				blocker := initial["eth_sendRawTransaction"]
				var raw string
				if blocker.Host != "rpc.mevblocker.io" || blocker.Path != "/fast" || blocker.Auth != "" || len(blocker.Params) != 1 ||
					json.Unmarshal(blocker.Params[0], &raw) != nil || raw != bundle.Transactions[0] {
					t.Fatal("MEV Blocker did not receive the same signed transaction")
				}
			}
			backend.mu.Lock()
			backend.advanceLocked("")
			backend.mu.Unlock()
			if !tc.fixed {
				retry := receive()
				var next relayBundle
				if retry.Method != "eth_sendBundle" || len(retry.Params) != 1 ||
					json.Unmarshal(retry.Params[0], &next) != nil || next.BlockNumber != "0x2" || !slices.Equal(next.Transactions, bundle.Transactions) {
					t.Fatalf("rebroadcast escaped the bundle route: %+v", retry)
				}
			}
			select {
			case extra := <-calls:
				t.Fatalf("unexpected extra route: %s", extra.Method)
			case <-time.After(25 * time.Millisecond):
			}
			// No configured write RPC has been used for these routes.
			if len(backend.attempts()) != 0 {
				t.Fatal("a submission went to the chain RPC")
			}
		})
	}
}
