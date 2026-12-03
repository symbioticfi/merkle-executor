package transaction

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestMainnetBundleRoutesAndPreviewOrdering(t *testing.T) {
	router, err := NewBundleRouter(1, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	slot := time.Unix(time.Now().Unix()+12, 0)
	target := BundleTarget{BlockNumber: 30, Earliest: slot, Latest: slot}
	txs := []string{"0x01", "0x02"}
	seed := [32]byte{1}
	final := router.submissions(txs, BundleTarget{BlockNumber: 30, Latest: slot}, bundleFinal, [32]byte{}, 0)
	names := make([]string, 0, len(final))
	for _, s := range final {
		names = append(names, s.route.name)
		if s.route.name == "flashbots" && (!slices.Contains(s.payload.Builders, "bloXroute") || !slices.Contains(s.payload.Builders, "rsync")) {
			t.Fatalf("Flashbots is missing additional registered builders: %v", s.payload.Builders)
		}
	}
	slices.Sort(names)
	want := []string{"aqua", "banana", "beaverbuild", "bob", "boba", "bombora", "btcs", "buildernet", "debuilder", "ethgas", "eureka", "flashbots", "quasar", "titan", "ultrasound"}
	if !slices.Equal(names, want) {
		t.Fatalf("unexpected builder catalog: %v", names)
	}

	preview := router.submissions(txs, target, bundlePreview, seed, 0)
	regions := make(map[string]int)
	for _, s := range preview {
		regions[s.route.name] = len(s.route.endpoints)
	}
	wantPreview := []string{"aqua", "bombora", "btcs", "buildernet", "debuilder", "eureka", "quasar"}
	gotPreview := slices.Sorted(maps.Keys(regions))
	if !slices.Equal(gotPreview, wantPreview) {
		t.Fatalf("unexpected exact-slot routes: %v", gotPreview)
	}
	for _, phase := range []bundlePhase{bundleWithdraw, bundleFinal} {
		got := make(map[string]int)
		for _, submission := range router.submissions(txs, target, phase, seed, 0) {
			got[submission.route.name]++
			if phase == bundleWithdraw && submission.route.offSlot {
				p := submission.payload
				if p.MinTimestamp != slot.Unix()+1 || p.MaxTimestamp != slot.Unix()+1 || !slices.Equal(p.Transactions, txs) {
					t.Fatalf("%s requires a signed off-slot withdrawal", submission.route.name)
				}
			}
		}
		if !maps.Equal(got, regions) {
			t.Fatalf("phase %d missed a region: %v", phase, got)
		}
	}
}

func TestMainnetBundleRoutesHonorOverrides(t *testing.T) {
	if configuredBuilderRoutes(8453, nil) != nil || len(configuredBuilderRoutes(1, []string{})) != 0 {
		t.Fatal("defaults escaped Ethereum mainnet or an explicit disable")
	}
	const override = "https://relay.example.invalid"
	routes := configuredBuilderRoutes(1, []string{override})
	if len(routes) != 1 || !slices.Equal(routes[0].endpoints, []string{override}) {
		t.Fatalf("explicit route override was lost: %v", routes)
	}
}

func TestBuilderHedgesAndRetriesBeforeCutoff(t *testing.T) {
	seen := make(chan string, 8)
	var retries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		seen <- req.URL.Path
		switch req.URL.Path {
		case "/slow":
			<-req.Context().Done()
		case "/retry":
			if retries.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fallthrough
		case "/fast":
			writeBuilderReply(w, builderACK)
		default:
			t.Errorf("unexpected builder endpoint %s", req.URL.Path)
		}
	}))
	defer server.Close()
	router, err := NewBundleRouter(1, []string{server.URL}, "")
	if err != nil {
		t.Fatal(err)
	}
	route := builderRoute{endpoints: []string{server.URL + "/slow", server.URL + "/fast"}, hedgeDelay: 25 * time.Millisecond}
	target := BundleTarget{BlockNumber: 2, Latest: time.Now().Add(3 * time.Second)}
	ctx, cancel := context.WithDeadline(t.Context(), target.Latest)
	defer cancel()
	if err := router.dispatch(ctx, target, []bundleSubmission{{route, relayBundle{BlockNumber: "0x2"}}}, false); err != nil {
		t.Fatal(err)
	}
	if got := [2]string{<-seen, <-seen}; got != [2]string{"/slow", "/fast"} {
		t.Fatalf("unexpected hedge requests: %v", got)
	}
	route.endpoints = []string{server.URL + "/retry"}
	if err := router.dispatch(ctx, target, []bundleSubmission{{route, relayBundle{BlockNumber: "0x2"}}}, false); err != nil {
		t.Fatal(err)
	}
	if got := retries.Load(); got != 2 {
		t.Fatalf("got %d sends, want initial and one retry", got)
	}
}

func TestExactSlotPreviewLifecycle(t *testing.T) {
	payloads := make(chan builderTestCall, 4)
	router, err := NewBundleRouter(1, []string{"https://builder.invalid"}, "")
	if err != nil {
		t.Fatal(err)
	}
	router.routes[0].name, router.routes[0].replacement = "aqua", replacementNonce
	builderFixture(t, router, func(call builderTestCall) string {
		payloads <- call
		if len(payloads) == 2 {
			return "null"
		}
		return builderACK
	})
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sign := func(nonce uint64, tip int64) []*types.Transaction {
		return []*types.Transaction{builderTransaction(t, key, nonce, tip)}
	}
	timestamp := time.Now().Unix() + 12
	timestamp -= (timestamp-1606824023)%12 - 12
	slot := time.Unix(timestamp, 0)
	target := BundleTarget{BlockNumber: 20, Earliest: slot, Latest: slot}
	p, err := router.StagePreview(t.Context(), sign(3, 5), target, BundlePreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Withdraw(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.Finalize(t.Context(), sign(4, 7)); err == nil {
		t.Fatal("preview replacement changed the nonce")
	}
	if err := p.Finalize(t.Context(), sign(3, 7)); err != nil {
		t.Fatal(err)
	}
	if err := p.Finalize(t.Context(), sign(3, 8)); err == nil {
		t.Fatal("final bytes changed at the same sequence")
	}
	target.Latest = target.Latest.Add(time.Second)
	if _, err := router.StagePreview(t.Context(), sign(3, 5), target, BundlePreviewOptions{}); err == nil {
		t.Fatal("preview accepted a timestamp window")
	}
	var uuid string
	for sequence := uint64(1); sequence <= 3; sequence++ {
		got := builderParam[relayBundle](t, receiveDelivery(t, payloads))
		if sequence == 1 {
			uuid = got.ReplacementUUID
		}
		if uuid == "" || got.ReplacementUUID != uuid || got.ReplacementNonce != sequence ||
			got.MinTimestamp != timestamp || got.MaxTimestamp != timestamp ||
			(len(got.Transactions) == 0) != (sequence == 2) {
			t.Fatalf("unexpected preview wire payload for sequence %d: %+v", sequence, got)
		}
	}
}

func writeBuilderReply(w http.ResponseWriter, result string) {
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":`+result+`}`)
}

func TestBuilderRegionsRankWarmProbesAndRaceTitan(t *testing.T) {
	router, err := NewBundleRouter(1, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range router.routes {
		if route.name != "titan" && route.name != "buildernet" {
			continue
		}
		if route.name == "titan" {
			cold, delay := router.regionOrder(route)
			if cold[0] != route.endpoints[1] || cold[1] != route.endpoints[2] || delay != 0 {
				t.Fatalf("cold Titan should immediately try EU and AP: %v, %v", cold, delay)
			}
		}
		now := time.Now()
		for i, milliseconds := range []int{90, 180, 120, 65} {
			for range 3 {
				router.samples[route.endpoints[i]] = append(router.samples[route.endpoints[i]], routeSample{
					at: now, elapsed: time.Duration(milliseconds) * time.Millisecond,
				})
			}
		}
		ranked, delay := router.regionOrder(route)
		wantDelay := 150 * time.Millisecond
		if route.name == "titan" {
			wantDelay = 0
		}
		if ranked[0] != route.endpoints[3] || ranked[1] != route.endpoints[2] || delay != wantDelay {
			t.Fatalf("unexpected warm %s route: %v, %v", route.name, ranked, delay)
		}
	}
}

func TestRelayRetryPolicyHonorsDefinitiveAndTransientResponses(t *testing.T) {
	for _, tc := range []struct {
		name, response, retryAfter string
		wantDelay                  time.Duration
	}{
		{"bad signature", `{"error":{"code":-32000,"message":"invalid signature"}}`, "", 0},
		{"invalid params", `{"error":{"code":-32602,"message":"retry later"}}`, "", 0},
		{"rate limit code", `{"error":{"code":429}}`, "", time.Second},
		{"rate limit message", `{"error":{"code":-32000,"message":"Rate Limit"}}`, "", time.Second},
		{"stale parent", `{"error":{"code":-32000,"message":"unknown parent"}}`, "", 150 * time.Millisecond},
		{"busy builder", `{"error":{"code":-32000,"message":"queue full"}}`, "", 250 * time.Millisecond},
		{"unknown error", `{"error":{"code":-32000,"message":"other"}}`, "", 0},
		{"retry after budget", `{"error":{"code":429}}`, "4", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, err := NewBundleRouter(1, []string{"https://builder.invalid"}, "")
				if err != nil {
					t.Fatal(err)
				}
				var calls []time.Time
				r.client.Transport = builderTestTransport(func(*http.Request) (*http.Response, error) {
					calls = append(calls, time.Now())
					body := tc.response
					if len(calls) > 1 {
						body = `{"jsonrpc":"2.0","id":1,"result":` + builderACK + `}`
					}
					header := make(http.Header)
					if tc.retryAfter != "" {
						header.Set("Retry-After", tc.retryAfter)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				ok := r.sendToRegion(t.Context(), "https://builder.invalid", "", []byte("{}"), false, false)
				if tc.wantDelay == 0 {
					if ok || len(calls) != 1 {
						t.Fatalf("unexpected retry after final error: %v", calls)
					}
					return
				}
				if !ok || len(calls) != 2 || calls[1].Sub(calls[0]) != tc.wantDelay {
					t.Fatalf("relay attempts %v, want one retry after %s", calls, tc.wantDelay)
				}
			})
		})
	}
}
