package transaction

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

const routeSampleHistory = 30 * time.Minute

type routeSample struct {
	at      time.Time
	elapsed time.Duration
}

type builderResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type builderReply struct {
	status   int
	rpc      builderResponse
	retryAt  time.Time
	received bool
}

// Warm refreshes idle connections and region rankings without blocking the
// signer. The mutex protects the probe interval and its rolling samples.
func (r *BundleRouter) Warm(ctx context.Context) {
	now := time.Now()
	r.mu.Lock()
	if ctx.Err() != nil || now.Sub(r.lastProbe) < 30*time.Second {
		r.mu.Unlock()
		return
	}
	r.lastProbe = now
	r.mu.Unlock()

	body := []byte(`{"jsonrpc":"2.0","method":"web3_clientVersion","id":1,"params":[]}`)
	auth, err := bundleAuthentication(body, r.key)
	if err != nil {
		return
	}
	for _, route := range r.routes {
		for _, endpoint := range route.endpoints {
			go r.probe(context.WithoutCancel(ctx), endpoint, auth, body)
		}
	}
}

func (r *BundleRouter) probe(ctx context.Context, endpoint, auth string, body []byte) {
	ctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	// Discard the first sample so connection setup doesn't drive route selection.
	if !probeResponse(r.post(ctx, endpoint, auth, body)) {
		return
	}
	start := time.Now()
	if !probeResponse(r.post(ctx, endpoint, auth, body)) {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	samples := r.samples[endpoint]
	if len(samples) == 5 {
		samples = samples[1:]
	}
	r.samples[endpoint] = append(samples, routeSample{now, now.Sub(start)})
}

func probeResponse(reply builderReply) bool {
	if reply.rpc.Error != nil && reply.rpc.Error.Code == -32601 {
		return true
	}
	return reply.status == http.StatusOK && reply.rpc.Error == nil && len(reply.rpc.Result) != 0
}

func (r *BundleRouter) medianLatency(endpoint string, now time.Time) time.Duration {
	var durations []time.Duration
	for _, s := range r.samples[endpoint] {
		if now.Sub(s.at) <= routeSampleHistory {
			durations = append(durations, s.elapsed)
		}
	}
	if len(durations) < 3 {
		return 0
	}
	slices.Sort(durations)
	return durations[len(durations)/2]
}

func (r *BundleRouter) regionOrder(route builderRoute) ([]string, time.Duration) {
	delay := route.hedgeDelay
	if delay == 0 {
		delay = 250 * time.Millisecond
	}
	endpoints := slices.Clone(route.endpoints)
	if len(endpoints) < 2 {
		return endpoints, delay
	}

	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	global := endpoints[0]
	globalRTT := r.medianLatency(global, now)
	regions := endpoints[1:]
	latency := make(map[string]time.Duration, len(regions))
	for _, endpoint := range regions {
		if elapsed := r.medianLatency(endpoint, now); elapsed > 0 {
			latency[endpoint] = elapsed
		}
	}
	slices.SortStableFunc(regions, func(a, b string) int {
		x, y := latency[a], latency[b]
		switch {
		case x == y:
			return 0
		case x != 0 && (y == 0 || x < y):
			return -1
		default:
			return 1
		}
	})
	if route.name == "titan" {
		// Titan's geo endpoint resolves to an existing region. Race two distinct
		// regions for the final bundle, using EU and Asia-Pacific at cold start.
		return append(regions, global), 0
	}
	fastest := latency[regions[0]]
	if fastest == 0 || globalRTT == 0 {
		return endpoints, delay
	}
	if tolerance := max(10*time.Millisecond, globalRTT/20); fastest <= globalRTT-tolerance ||
		len(regions) > 1 && latency[regions[1]] != 0 && fastest <= globalRTT+tolerance {
		endpoints = append(regions, global)
		globalRTT = fastest
	}
	return endpoints, max(150*time.Millisecond, min(750*time.Millisecond, 2*globalRTT))

}

func (r *BundleRouter) sendToBuilder(ctx context.Context, submission bundleSubmission) bool {
	nullACK := len(submission.payload.Transactions) == 0 && (submission.route.name == "aqua" || submission.route.name == "eureka" || submission.route.name == "debuilder")
	body, err := json.Marshal(struct {
		JSONRPC string         `json:"jsonrpc"`
		Method  string         `json:"method"`
		ID      int            `json:"id"`
		Params  [1]relayBundle `json:"params"`
	}{"2.0", "eth_sendBundle", 1, [1]relayBundle{submission.payload}})
	if err != nil {
		return false
	}
	auth, err := bundleAuthentication(body, r.key)
	if err != nil {
		return false
	}

	endpoints, hedgeDelay := r.regionOrder(submission.route)
	if len(endpoints) == 1 {
		return r.sendToRegion(ctx, endpoints[0], auth, body, nullACK, submission.route.name == "eureka")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan bool, len(endpoints))
	send := func(endpoint string) {
		go func() {
			results <- r.sendToRegion(ctx, endpoint, auth, body, nullACK, submission.route.name == "eureka")
		}()
	}
	send(endpoints[0])
	next, pending := 1, 1
	timer := time.NewTimer(max(hedgeDelay, 150*time.Millisecond))
	defer timer.Stop()
	advance := func() {
		if next < len(endpoints) {
			pending++
			send(endpoints[next])
			next++
			timer.Reset(max(hedgeDelay, 150*time.Millisecond))
		}
	}
	if hedgeDelay == 0 {
		advance()
	}
	for pending != 0 {
		select {
		case ok := <-results:
			if ok {
				return true
			}
			pending--
			if pending == 0 {
				advance()
			}
		case <-timer.C:
			advance()
		case <-ctx.Done():
			return false
		}
	}
	return false
}

func (r *BundleRouter) sendToRegion(ctx context.Context, endpoint, auth string, body []byte, nullACK, eureka bool) bool {
	for i := range 2 {
		attempt, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		reply := r.post(attempt, endpoint, auth, body)
		cancel()
		if reply.acknowledged(nullACK) {
			return true
		}
		backoff := reply.backoff(eureka)
		if i != 0 || backoff == 0 || ctx.Err() != nil {
			return false
		}
		now := time.Now()
		wait := max(backoff, reply.retryAt.Sub(now))
		if deadline, ok := ctx.Deadline(); wait > 2*time.Second || ok && !now.Add(wait).Before(deadline) {
			return false
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return false
		}
	}
	return false
}

func (r *BundleRouter) post(ctx context.Context, endpoint, auth string, body []byte) builderReply {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return builderReply{}
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("X-Flashbots-Signature", auth)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return builderReply{}
	}
	defer resp.Body.Close()
	reply := builderReply{status: resp.StatusCode, received: true}
	// Read through EOF for keep-alives without buffering an unbounded response.
	response, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err == nil && json.Unmarshal(response, &reply.rpc) != nil {
		reply.rpc = builderResponse{}
	}
	if value := resp.Header.Get("Retry-After"); value != "" {
		switch seconds, err := strconv.ParseInt(value, 10, 32); {
		case err == nil && seconds >= 0:
			reply.retryAt = time.Now().Add(time.Duration(seconds) * time.Second)
		default:
			reply.retryAt, _ = http.ParseTime(value)
		}
	}
	return reply
}

func (r builderReply) acknowledged(nullACK bool) bool {
	if r.status != http.StatusOK || r.rpc.Error != nil {
		return false
	}
	if nullACK && bytes.Equal(r.rpc.ID, []byte("1")) && bytes.Equal(r.rpc.Result, []byte("null")) {
		return true
	}
	var hash common.Hash
	if json.Unmarshal(r.rpc.Result, &hash) == nil {
		return hash != (common.Hash{})
	}
	var ack struct {
		BundleHash common.Hash `json:"bundleHash"`
	}
	return json.Unmarshal(r.rpc.Result, &ack) == nil && ack.BundleHash != (common.Hash{})
}

func (r builderReply) backoff(eureka bool) time.Duration {
	if r.rpc.Error != nil {
		msg := strings.ToLower(r.rpc.Error.Message)
		switch r.rpc.Error.Code {
		case 3, -32600, -32601, -32602:
			return 0
		case 429:
			return time.Second
		}
		for _, terminal := range []string{"revert", "unauthoriz", "forbidden", "invalid signature", "authentication", "nonce too", "invalid nonce", "nonce mismatch", "insufficient funds", "insufficient balance"} {
			if strings.Contains(msg, terminal) {
				return 0
			}
		}
		if strings.Contains(msg, "too many requests") || strings.Contains(msg, "rate limit") {
			return time.Second
		}
		for _, transient := range []string{"unknown parent", "unknown block", "stale parent", "header not found", "node is behind", "parent not", "too early"} {
			if strings.Contains(msg, transient) {
				return 150 * time.Millisecond
			}
		}
		if strings.Contains(msg, "busy") || strings.Contains(msg, "unavailable") || strings.Contains(msg, "overloaded") || strings.Contains(msg, "queue full") {
			return 250 * time.Millisecond
		}
	}
	if r.status == http.StatusTooManyRequests || eureka && bytes.Equal(r.rpc.ID, []byte("null")) && bytes.Equal(r.rpc.Result, []byte("null")) {
		return time.Second
	}
	if !r.received || r.status == http.StatusRequestTimeout || r.status >= 500 || r.status == http.StatusOK && r.rpc.Error == nil && len(r.rpc.Result) == 0 {
		return 150 * time.Millisecond
	}
	return 0
}
