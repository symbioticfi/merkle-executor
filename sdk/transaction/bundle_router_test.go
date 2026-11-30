package transaction

import (
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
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
	var seed [32]byte
	seed[0] = 1

	final := router.submissions(txs, BundleTarget{BlockNumber: 30, Latest: slot}, bundleFinal, [32]byte{}, 0)
	for _, name := range []string{"flashbots", "buildernet", "titan", "aqua", "quasar", "btcs", "bombora", "debuilder", "eureka", "bob", "banana", "ethgas", "ultrasound", "boba", "beaverbuild"} {
		if !slices.ContainsFunc(final, func(s bundleSubmission) bool { return s.route.name == name }) {
			t.Errorf("missing core-synchronizer route %s", name)
		}
	}
	for _, s := range final {
		if s.route.name == "flashbots" && (!slices.Contains(s.payload.Builders, "bloXroute") || !slices.Contains(s.payload.Builders, "rsync")) {
			t.Fatalf("Flashbots is missing additional registered builders: %v", s.payload.Builders)
		}
	}

	preview := router.submissions(txs, target, bundlePreview, seed, 0)
	withdraw := router.submissions(txs, target, bundleWithdraw, seed, 0)
	replacement := router.submissions(txs, target, bundleFinal, seed, 0)
	if len(preview) != 7 {
		t.Fatalf("unexpected exact-slot routes: %d", len(preview))
	}
	for _, s := range preview {
		if s.payload.MinTimestamp != slot.Unix() || s.payload.MaxTimestamp != slot.Unix() {
			t.Fatalf("preview for %s is outside the exact slot", s.route.name)
		}
		sequence := func(p relayBundle) uint64 { return p.ReplacementNonce + p.ReplacementSeqNumber }
		if sequence(s.payload) != 1 || s.payload.ReplacementUUID == "" {
			t.Fatalf("invalid preview identity for %s", s.route.name)
		}
		var withdrawals, replacements int
		for _, c := range withdraw {
			if c.route.name != s.route.name {
				continue
			}
			withdrawals++
			if s.payload.ReplacementUUID != c.payload.ReplacementUUID || sequence(c.payload) != 2 {
				t.Fatalf("invalid withdrawal identity for %s", s.route.name)
			}
			if s.route.offSlot {
				if c.payload.MinTimestamp != slot.Unix()+1 || c.payload.MaxTimestamp != slot.Unix()+1 || !slices.Equal(c.payload.Transactions, txs) {
					t.Fatalf("%s requires a signed off-slot withdrawal", s.route.name)
				}
			} else if len(c.payload.Transactions) != 0 {
				t.Fatalf("%s should receive an empty replacement", s.route.name)
			}
		}
		for _, f := range replacement {
			if f.route.name != s.route.name {
				continue
			}
			replacements++
			if s.payload.ReplacementUUID != f.payload.ReplacementUUID || sequence(f.payload) != 3 {
				t.Fatalf("invalid final identity for %s", s.route.name)
			}
		}
		if withdrawals != len(s.route.endpoints) || replacements != len(s.route.endpoints) {
			t.Fatalf("later stages missed a region for %s", s.route.name)
		}
	}
}

func TestMainnetBundleRouterHonorsExplicitOverrides(t *testing.T) {
	for _, tc := range []struct {
		chain uint64
		urls  []string
	}{
		{chain: 8453},
		{chain: 1, urls: []string{}},
	} {
		router, err := NewBundleRouter(tc.chain, tc.urls, "")
		if err != nil || router != nil {
			t.Fatalf("built-in mainnet routes escaped chain or explicit disable: router=%v err=%v", router, err)
		}
	}
	router, err := NewBundleRouter(1, []string{"https://relay.example.invalid"}, "")
	if err != nil || router == nil || len(router.routes) != 1 ||
		router.routes[0].endpoints[0] != "https://relay.example.invalid" {
		t.Fatalf("explicit route override was lost: %v", err)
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
			writeBuilderReply(w, `"0x0100000000000000000000000000000000000000000000000000000000000000"`)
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
	payloads := make(chan relayBundle, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Params [1]relayBundle `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		payloads <- body.Params[0]
		if len(body.Params[0].Transactions) == 0 {
			writeBuilderReply(w, "null")
		} else {
			writeBuilderReply(w, `"0x0100000000000000000000000000000000000000000000000000000000000000"`)
		}
	}))
	defer server.Close()
	router, err := NewBundleRouter(1, []string{server.URL}, "")
	if err != nil {
		t.Fatal(err)
	}
	router.routes[0].name, router.routes[0].replacement = "aqua", replacementNonce

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sign := func(nonce uint64, tip int64) *types.Transaction {
		tx, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(1)), &types.DynamicFeeTx{
			ChainID: big.NewInt(1), To: &common.Address{2}, Gas: 21_000,
			GasFeeCap: big.NewInt(100), GasTipCap: big.NewInt(tip), Nonce: nonce,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	timestamp := time.Now().Unix() + 12
	timestamp -= (timestamp-1606824023)%12 - 12
	slot := time.Unix(timestamp, 0)
	target := BundleTarget{BlockNumber: 20, Earliest: slot, Latest: slot}
	p, err := router.StagePreview(t.Context(), []*types.Transaction{sign(3, 5)}, target, BundlePreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Withdraw(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.Finalize(t.Context(), []*types.Transaction{sign(4, 7)}); err == nil {
		t.Fatal("preview replacement changed the nonce")
	}
	if err := p.Finalize(t.Context(), []*types.Transaction{sign(3, 7)}); err != nil {
		t.Fatal(err)
	}
	if err := p.Finalize(t.Context(), []*types.Transaction{sign(3, 8)}); err == nil {
		t.Fatal("final bytes changed at the same sequence")
	}
	target.Latest = target.Latest.Add(time.Second)
	if _, err := router.StagePreview(t.Context(), []*types.Transaction{sign(3, 5)}, target, BundlePreviewOptions{}); err == nil {
		t.Fatal("preview accepted a timestamp window")
	}
	var uuid string
	for sequence := uint64(1); sequence <= 3; sequence++ {
		got := <-payloads
		if sequence == 1 {
			uuid = got.ReplacementUUID
		}
		if uuid == "" || got.ReplacementUUID != uuid || got.ReplacementNonce != sequence ||
			got.MinTimestamp != timestamp || got.MaxTimestamp != timestamp {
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
