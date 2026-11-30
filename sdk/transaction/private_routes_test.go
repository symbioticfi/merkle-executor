package transaction

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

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
			calls := make(chan builderTestCall, 8)
			builderFixture(t, router, func(call builderTestCall) string {
				if call.Method != "web3_clientVersion" {
					calls <- call
				}
				return builderACK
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
			initial := make(map[string]builderTestCall)
			count := 1
			if tc.private {
				count = 3
			}
			for range count {
				call := receiveDelivery(t, calls)
				initial[call.Method] = call
			}
			bundle := builderParam[relayBundle](t, initial["eth_sendBundle"])
			if bundle.BlockNumber != "0x1" || len(bundle.Transactions) != tc.requests {
				t.Fatalf("wrong initial bundle: %+v", bundle)
			}
			if tc.private {
				protect := initial["eth_sendPrivateTransaction"]
				p := builderParam[privateTransaction](t, protect)
				if protect.URL.Host != "relay.flashbots.net" || protect.Header.Get("X-Flashbots-Signature") == "" ||
					p.MaxBlockNumber != "0x2" || p.Tx != bundle.Transactions[0] || !p.Preferences.Fast {
					t.Fatalf("unexpected Flashbots private request: %+v", p)
				}
				blocker := initial["eth_sendRawTransaction"]
				raw := builderParam[string](t, blocker)
				if blocker.URL.Host != "rpc.mevblocker.io" || blocker.URL.Path != "/fast" ||
					blocker.Header.Get("X-Flashbots-Signature") != "" || raw != bundle.Transactions[0] {
					t.Fatal("MEV Blocker did not receive the same signed transaction")
				}
			}
			backend.mu.Lock()
			backend.advanceLocked("")
			backend.mu.Unlock()
			if !tc.fixed {
				retry := receiveDelivery(t, calls)
				next := builderParam[relayBundle](t, retry)
				if retry.Method != "eth_sendBundle" || next.BlockNumber != "0x2" || !slices.Equal(next.Transactions, bundle.Transactions) {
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
