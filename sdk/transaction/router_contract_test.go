package transaction

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"math/big"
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

func TestRelayAcknowledgesOnlyTheSubmittedRequest(t *testing.T) {
	const accepted = `{"jsonrpc":"2.0","id":1,"result":` + builderACK + `}`
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"matching ID", accepted, true},
		{"different ID", strings.Replace(accepted, `"id":1`, `"id":2`, 1), false},
		{"missing ID", strings.Replace(accepted, `"id":1,`, "", 1), false},
		{"within response bound", accepted + strings.Repeat(" ", (64<<10)-len(accepted)), true},
		{"oversize response", accepted + strings.Repeat(" ", (64<<10)-len(accepted)+1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := &BundleRouter{client: &http.Client{Transport: builderTestTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
			if ok := router.sendPrivate(t.Context(), "https://relay.invalid", "eth_sendRawTransaction", []string{"0x01"}, false); ok != tc.want {
				t.Fatalf("acknowledged=%t want=%t", ok, tc.want)
			}
		})
	}
}

func TestConfiguredRelayIdentityAndRedirectPolicy(t *testing.T) {
	const known = "https://rpc.titanbuilder.xyz"
	routes := configuredBuilderRoutes(1, []string{known, known, "https://other.invalid"})
	if len(routes) != 2 || routes[0].name != "titan" || !slices.Equal(routes[0].endpoints, []string{known}) || routes[1].name != "" {
		t.Fatal(routes)
	}
	for _, tc := range []struct {
		name     string
		chain    uint64
		urls     []string
		key      string
		disabled bool
	}{
		{"disabled", 2, nil, "", true}, {"invalid URL", 1, []string{"ftp://invalid"}, "", false}, {"invalid key", 1, []string{known}, "bad", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewBundleRouter(tc.chain, tc.urls, tc.key)
			if r != nil || (err == nil) != tc.disabled {
				t.Fatalf("router=%v err=%v", r, err)
			}
		})
	}
	var followed atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer destination.Close()
	source := httptest.NewServer(http.RedirectHandler(destination.URL, http.StatusTemporaryRedirect))
	defer source.Close()
	r, err := NewBundleRouter(1, []string{source.URL}, "")
	if err != nil {
		t.Fatal(err)
	}
	if r.sendPrivate(t.Context(), source.URL, "eth_sendRawTransaction", []string{"0x01"}, false) || followed.Load() != 0 {
		t.Fatal("relay redirect forwarded a submission")
	}
}

func TestExactPreviewRejectsUnusableInputsBeforeDelivery(t *testing.T) {
	r, err := NewBundleRouter(1, []string{"https://relay.invalid"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	builderFixture(t, r, func(builderTestCall) string { calls.Add(1); return builderACK })
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	txs := []*types.Transaction{builderTransaction(t, key, 4, 3)}
	now := time.Now().Unix()
	slot := time.Unix(now+24-(now-1606824023)%12, 0)
	target := BundleTarget{BlockNumber: 10, Earliest: slot, Latest: slot}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		txs  []*types.Transaction
		last uint64
		want string
	}{
		{"canceled", canceled, txs, 0, "context canceled"}, {"range", t.Context(), txs, 13, "block range"},
		{"empty", t.Context(), nil, 0, "empty transaction"}, {"nil member", t.Context(), []*types.Transaction{nil}, 0, "missing bundle transaction"},
		{"wrong chain", t.Context(), []*types.Transaction{types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(2)})}, 0, "chain ID mismatch"},
		{"unsigned", t.Context(), []*types.Transaction{types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(1)})}, 0, "recover bundle transaction sender"},
		{"no sequenced routes", t.Context(), txs, 0, "no route supports"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := r.StagePreview(tc.ctx, tc.txs, target, BundlePreviewOptions{MaxBlockNumber: tc.last})
			if p != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("preview=%v err=%v", p, err)
			}
		})
	}
	if err := r.Broadcast(t.Context(), nil, target); err == nil {
		t.Fatal("empty broadcast accepted")
	}
	invalid := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(1), Value: big.NewInt(-1)})
	if err := r.Broadcast(t.Context(), []*types.Transaction{invalid}, target); err == nil || !strings.Contains(err.Error(), "encode bundle transaction") {
		t.Fatalf("invalid value: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("%d deliveries before validation", calls.Load())
	}

	r.routes = []builderRoute{{name: "debuilder", endpoints: []string{"https://first.invalid"}, replacement: replacementSequence}, {name: "quasar", endpoints: []string{"https://second.invalid"}, replacement: replacementSequence}, {name: "height-only", timestamps: heightOnly, endpoints: []string{"https://untimed.invalid"}}}
	if submitted := r.submissions([]string{"0x01"}, target, bundleFinal, [32]byte{}, 0); len(submitted) != 2 {
		t.Fatalf("timestamp bounded bundle reached a height-only route: %v", submitted)
	}
	p, err := r.StagePreview(t.Context(), txs, target, BundlePreviewOptions{MaxBlockNumber: 12})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("range preview reached %d routes", calls.Load())
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		txs  []*types.Transaction
	}{{"cancel", canceled, txs}, {"missing nonce", t.Context(), nil}, {"missing bytes", t.Context(), []*types.Transaction{nil}}} {
		t.Run(tc.name, func(t *testing.T) {
			if err := p.Finalize(tc.ctx, tc.txs); err == nil {
				t.Fatal("unexpected finalization")
			}
		})
	}
	if err := p.Finalize(t.Context(), txs); err != nil {
		t.Fatal(err)
	}
	if err := p.Withdraw(t.Context()); err == nil {
		t.Fatal("withdrew a finalized preview")
	}
}

func TestBuilderProbeAndIngressFailureBoundaries(t *testing.T) {
	r, err := NewBundleRouter(1, []string{"https://relay.invalid"}, "")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := r.routes[0].endpoints[0]
	var seq []string
	r.client.Transport = builderTestTransport(func(req *http.Request) (*http.Response, error) {
		body := seq[0]
		seq = seq[1:]
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	const ok = `{"result":"fixture"}`
	const methodMissing = `{"error":{"code":-32601}}`
	for _, seqCase := range [][]string{{"invalid"}, {ok, "invalid"}, {methodMissing, methodMissing}, {ok, ok}, {ok, ok}, {ok, ok}, {ok, ok}, {ok, ok}} {
		seq = slices.Clone(seqCase)
		r.probe(t.Context(), endpoint, "", nil)
		if len(seq) != 0 {
			t.Fatal("unexpected number of probes")
		}
	}
	if len(r.samples[endpoint]) != 5 {
		t.Fatal(r.samples)
	}
	// An unusable authentication identity must stop delivery before opening a connection.
	r.key, err = ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r.Warm(t.Context())
	if r.sendToBuilder(t.Context(), bundleSubmission{route: r.routes[0]}) || r.sendPrivate(t.Context(), endpoint, "eth_sendPrivateTransaction", nil, true) || r.sendPrivate(t.Context(), endpoint, "invalid", make(chan int), false) {
		t.Fatal("sent an unencodable or unsigned request")
	}
	if got := r.post(t.Context(), ":bad url", "", nil); got.status != 0 {
		t.Fatal(got)
	}
}

func TestDispatchCutoffsAndFailedHedges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, err := NewBundleRouter(1, []string{"https://one.invalid"}, "")
		if err != nil {
			t.Fatal(err)
		}
		var attempts atomic.Int32
		r.client.Transport = builderTestTransport(func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})
		target := BundleTarget{BlockNumber: 2, Latest: time.Now().Add(time.Minute)}
		denied := bundleSubmission{route: builderRoute{name: "titan", endpoints: []string{"https://global.invalid", "https://eu.invalid", "https://ap.invalid"}}}
		subs := []bundleSubmission{denied}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if !errors.Is(r.dispatch(ctx, target, subs, false), context.Canceled) {
			t.Fatal("ignored canceled dispatch")
		}
		if err := r.dispatch(t.Context(), BundleTarget{}, subs, false); err == nil || !strings.Contains(err.Error(), "invalid bundle target") {
			t.Fatal(err)
		}
		if err := r.dispatch(t.Context(), target, nil, false); err == nil || !strings.Contains(err.Error(), "no builder") {
			t.Fatal(err)
		}
		if err := r.dispatch(t.Context(), BundleTarget{BlockNumber: 2, Latest: time.Now().Add(-time.Second)}, subs, false); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if attempts.Load() != 0 {
			t.Fatal("opened a connection before checking target")
		}
		if err := r.dispatch(t.Context(), target, subs, true); err == nil || !strings.Contains(err.Error(), "acknowledgments were unavailable") || attempts.Load() != 3 {
			t.Fatalf("attempts=%d err=%v", attempts.Load(), err)
		}

		ctx, cancel = context.WithCancel(t.Context())
		r.client.Transport = builderTestTransport(func(req *http.Request) (*http.Response, error) {
			cancel()
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		if err := r.dispatch(ctx, target, subs, false); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		// Dispatched routes continue up to the bounded submission deadline.
		time.Sleep(6 * time.Second)
		synctest.Wait()
	})
}

func TestRegionCancellationDuringRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, err := NewBundleRouter(1, []string{"https://one.invalid"}, "")
		if err != nil {
			t.Fatal(err)
		}
		var requests int
		retryAt := time.Now().Truncate(time.Second).Add(time.Second)
		r.client.Transport = builderTestTransport(func(*http.Request) (*http.Response, error) {
			requests++
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{retryAt.UTC().Format(http.TimeFormat)}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})
		if got := r.post(t.Context(), "https://one.invalid", "", nil); !got.retryAt.Equal(retryAt) || got.backoff(false) != time.Second {
			t.Fatalf("retry-at=%s backoff=%s", got.retryAt, got.backoff(false))
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan bool, 1)
		go func() { done <- r.sendToRegion(ctx, "https://one.invalid", "", nil, false, false) }()
		synctest.Wait()
		cancel()
		if <-done || requests != 2 {
			t.Fatalf("issued another request after cancellation: %d", requests)
		}
	})
}
