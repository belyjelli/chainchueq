package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Endpoint struct {
	URL            string    `json:"url"`
	Tracking       string    `json:"tracking,omitempty"`
	Custom         bool      `json:"custom,omitempty"`
	Failures       int       `json:"failures"`
	Successes      int       `json:"successes"`
	LastError      string    `json:"last_error,omitempty"`
	LastLatencyMs  int64     `json:"last_latency_ms"`
	LastSuccess    time.Time `json:"last_success,omitempty"`
	CooldownUntil  time.Time `json:"cooldown_until,omitempty"`
	ConsecutiveErr int       `json:"consecutive_errors"`
}

type ChainState struct {
	Chain       Chain
	Endpoints   []*Endpoint
	StartIdx    int
	LatestBlock string
	LastChecked time.Time
	Custom      bool
}

type ChainStore struct {
	mu           sync.Mutex
	chains       map[int]*ChainState
	order        []int
	cachePath    string
	customPath   string
	custom       map[int][]CustomEndpoint
	customChains map[int]CustomChainMeta
	fetchedAt    time.Time
	source       string
	timeout      time.Duration
}

func NewChainStore(chains []Chain, cachePath, customPath string, fetchedAt time.Time, source string, timeout time.Duration) *ChainStore {
	custom, customChains := loadCustomEndpoints(customPath)
	s := &ChainStore{
		chains:       make(map[int]*ChainState, len(chains)),
		cachePath:    cachePath,
		customPath:   customPath,
		custom:       custom,
		customChains: customChains,
		fetchedAt:    fetchedAt,
		source:       source,
		timeout:      timeout,
	}
	s.setChains(chains)
	return s
}

func (s *ChainStore) setChains(chains []Chain) {
	m := make(map[int]*ChainState, len(chains))
	order := make([]int, 0, len(chains))
	for _, c := range chains {
		if c.ChainID <= 0 {
			continue
		}
		if _, dup := m[c.ChainID]; dup {
			continue
		}
		cc := c
		cc.RPC = cleanRPCs(c.RPC)
		st := &ChainState{Chain: cc}
		for _, r := range cc.RPC {
			st.Endpoints = append(st.Endpoints, &Endpoint{URL: r.URL, Tracking: r.Tracking})
		}
		m[c.ChainID] = st
		order = append(order, c.ChainID)
	}
	s.applyCustomEndpoints(m)
	order = order[:0]
	for cid := range m {
		order = append(order, cid)
	}
	sort.Ints(order)
	s.chains = m
	s.order = order
}

func (s *ChainStore) GetChain(id int) (*ChainState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.chains[id]
	return st, ok
}

func (s *ChainStore) Refresh() (int, time.Time, string, error) {
	chains, fetchedAt, source, changed, err := loadChainCache(s.cachePath, 0, true)
	if err != nil {
		return 0, time.Time{}, "", err
	}
	custom, customChains := loadCustomEndpoints(s.customPath)
	s.mu.Lock()
	customChanged := !reflect.DeepEqual(s.custom, custom) || !reflect.DeepEqual(s.customChains, customChains)
	if customChanged {
		s.custom = custom
		s.customChains = customChains
	}
	if changed || customChanged {
		s.setChains(chains)
	}
	s.fetchedAt = fetchedAt
	s.source = source
	n := len(s.chains)
	s.mu.Unlock()
	return n, fetchedAt, source, nil
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type jsonRPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// rpcAppError marks an application-level JSON-RPC error (e.g. execution reverted).
// It proves the endpoint is reachable, so callers must not penalize/rotate it.
type rpcAppError struct {
	Code    int
	Message string
}

func (e *rpcAppError) Error() string {
	return fmt.Sprintf("RPC error %d: %s", e.Code, e.Message)
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *jsonRPCError   `json:"error"`
}

type RPCAttempt struct {
	URL       string `json:"url"`
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

type RPCResult struct {
	Result     json.RawMessage `json:"result"`
	Endpoint   string          `json:"endpoint"`
	ChainID    int             `json:"chain_id"`
	ChainName  string          `json:"chain_name"`
	LatencyMs  int64           `json:"latency_ms"`
	Attempts   int             `json:"attempts"`
	AttemptLog []RPCAttempt    `json:"attempt_log,omitempty"`
}

func doRPCOnce(ctx context.Context, client *http.Client, url, method string, params any) (json.RawMessage, error) {
	body, err := json.Marshal(jsonRPCRequest{JSONRPC: "2.0", ID: 1, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "chaincheck-mcp/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(b))
		if len(snippet) > 160 {
			snippet = snippet[:160]
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	var r jsonRPCResponse
	if err := json.Unmarshal(b, &r); err != nil {
		snippet := strings.TrimSpace(string(b))
		if len(snippet) > 120 {
			snippet = snippet[:120]
		}
		return nil, fmt.Errorf("invalid JSON-RPC response: %v (%s)", err, snippet)
	}
	if r.Error != nil {
		lc := strings.ToLower(r.Error.Message)
		if r.Error.Code == 3 || strings.Contains(lc, "revert") || r.Error.Code == -32602 {
			return nil, &rpcAppError{Code: r.Error.Code, Message: r.Error.Message}
		}
		// Endpoint-specific rejection (range limit, rate limit, unsupported method, auth, etc.):
		// treat as a transport failure so Call rotates to another endpoint.
		return nil, fmt.Errorf("RPC error %d: %s", r.Error.Code, r.Error.Message)
	}
	if len(r.Result) == 0 {
		return json.RawMessage("null"), nil
	}
	return r.Result, nil
}

func (s *ChainStore) Call(chainID int, method string, params any, timeout time.Duration, maxAttempts int) (*RPCResult, error) {
	st, ok := s.GetChain(chainID)
	if !ok {
		return nil, fmt.Errorf("chain %d not found in chainlist", chainID)
	}
	if len(st.Endpoints) == 0 {
		return nil, fmt.Errorf("chain %d (%s) has no usable HTTP RPC endpoints", chainID, st.Chain.Name)
	}
	if timeout <= 0 {
		timeout = s.timeout
	}
	if params == nil {
		params = []any{}
	}
	client := &http.Client{Timeout: timeout}

	s.mu.Lock()
	n := len(st.Endpoints)
	start := st.StartIdx % n
	s.mu.Unlock()

	if maxAttempts <= 0 || maxAttempts > n {
		maxAttempts = n
		if maxAttempts > 12 {
			maxAttempts = 12
		}
	}

	var attemptLog []RPCAttempt
	var lastErr error
	now := time.Now()

	// Build candidate order: eligible (not cooling down) first, then cooling ones as reconnect fallback.
	type cand struct {
		ep    *Endpoint
		index int
	}
	eligible := make([]cand, 0, n)
	cooling := make([]cand, 0, n)
	s.mu.Lock()
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		ep := st.Endpoints[idx]
		if now.Before(ep.CooldownUntil) {
			cooling = append(cooling, cand{ep, idx})
		} else {
			eligible = append(eligible, cand{ep, idx})
		}
	}
	s.mu.Unlock()
	// Prefer endpoints with no/low failures among eligible.
	sort.SliceStable(eligible, func(i, j int) bool {
		fi, fj := 0, 0
		s.mu.Lock()
		fi = eligible[i].ep.ConsecutiveErr
		fj = eligible[j].ep.ConsecutiveErr
		s.mu.Unlock()
		return fi < fj
	})
	candidates := append(eligible, cooling...)
	if len(candidates) > maxAttempts {
		candidates = candidates[:maxAttempts]
	}

	for _, c := range candidates {
		t0 := time.Now()
		res, err := doRPCOnce(context.Background(), client, c.ep.URL, method, params)
		lat := time.Since(t0).Milliseconds()
		s.mu.Lock()
		if err == nil {
			c.ep.Successes++
			c.ep.Failures = 0
			c.ep.ConsecutiveErr = 0
			c.ep.LastError = ""
			c.ep.LastLatencyMs = lat
			c.ep.LastSuccess = time.Now().UTC()
			c.ep.CooldownUntil = time.Time{}
			st.StartIdx = (c.index + 1) % n
			if method == "eth_blockNumber" {
				var hs string
				if json.Unmarshal(res, &hs) == nil {
					if n, e := strconv.ParseInt(strings.TrimPrefix(hs, "0x"), 16, 64); e == nil {
						st.LatestBlock = strconv.FormatInt(n, 10)
					}
				}
			}
			s.mu.Unlock()
			attemptLog = append(attemptLog, RPCAttempt{URL: c.ep.URL, OK: true, LatencyMs: lat})
			return &RPCResult{
				Result:     res,
				Endpoint:   c.ep.URL,
				ChainID:    chainID,
				ChainName:  st.Chain.Name,
				LatencyMs:  lat,
				Attempts:   len(attemptLog),
				AttemptLog: attemptLog,
			}, nil
		}
		var appErr *rpcAppError
		if errors.As(err, &appErr) {
			// Endpoint is healthy; the call itself reverted/rejected.
			// s.mu is already held from the check above.
			c.ep.Successes++
			c.ep.Failures = 0
			c.ep.ConsecutiveErr = 0
			c.ep.LastError = ""
			c.ep.LastLatencyMs = lat
			c.ep.LastSuccess = time.Now().UTC()
			c.ep.CooldownUntil = time.Time{}
			st.StartIdx = (c.index + 1) % n
			s.mu.Unlock()
			attemptLog = append(attemptLog, RPCAttempt{URL: c.ep.URL, OK: true, LatencyMs: lat, Error: appErr.Error()})
			return &RPCResult{
				ChainID:    chainID,
				ChainName:  st.Chain.Name,
				Endpoint:   c.ep.URL,
				LatencyMs:  lat,
				Attempts:   len(attemptLog),
				AttemptLog: attemptLog,
			}, appErr
		}
		lastErr = err
		c.ep.Failures++
		c.ep.ConsecutiveErr++
		c.ep.LastError = truncateStr(err.Error(), 300)
		c.ep.LastLatencyMs = lat
		backoff := time.Duration(10*(1<<minInt(c.ep.ConsecutiveErr-1, 6))) * time.Second
		if backoff > 10*time.Minute {
			backoff = 10 * time.Minute
		}
		c.ep.CooldownUntil = time.Now().Add(backoff)
		s.mu.Unlock()
		attemptLog = append(attemptLog, RPCAttempt{URL: c.ep.URL, OK: false, LatencyMs: lat, Error: truncateStr(err.Error(), 200)})
	}
	return &RPCResult{
		ChainID:    chainID,
		ChainName:  st.Chain.Name,
		Attempts:   len(attemptLog),
		AttemptLog: attemptLog,
	}, fmt.Errorf("all %d RPC attempt(s) failed for chain %d (%s): %v", len(attemptLog), chainID, st.Chain.Name, lastErr)
}

type ProbeResult struct {
	URL       string `json:"url"`
	Tracking  string `json:"tracking,omitempty"`
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latency_ms"`
	Block     string `json:"block,omitempty"`
	ChainIDOK bool   `json:"chain_id_ok"`
	Error     string `json:"error,omitempty"`
}

func probeEndpoint(ctx context.Context, ep *Endpoint, expectedChainID int, timeout time.Duration) ProbeResult {
	res := ProbeResult{URL: ep.URL, Tracking: ep.Tracking}
	client := &http.Client{Timeout: timeout}
	t0 := time.Now()
	rawChain, err := doRPCOnce(ctx, client, ep.URL, "eth_chainId", []any{})
	if err != nil {
		res.LatencyMs = time.Since(t0).Milliseconds()
		res.Error = truncateStr(err.Error(), 240)
		return res
	}
	var chainHex string
	if err := json.Unmarshal(rawChain, &chainHex); err != nil {
		res.LatencyMs = time.Since(t0).Milliseconds()
		res.Error = "invalid eth_chainId result: " + truncateStr(string(rawChain), 80)
		return res
	}
	gotID, _ := strconv.ParseInt(strings.TrimPrefix(chainHex, "0x"), 16, 64)
	if int(gotID) != expectedChainID {
		res.LatencyMs = time.Since(t0).Milliseconds()
		res.Error = fmt.Sprintf("chain id mismatch: got %d expected %d", gotID, expectedChainID)
		return res
	}
	res.ChainIDOK = true
	rawBlock, err := doRPCOnce(ctx, client, ep.URL, "eth_blockNumber", []any{})
	res.LatencyMs = time.Since(t0).Milliseconds()
	if err != nil {
		res.Error = truncateStr(err.Error(), 240)
		return res
	}
	var blockHex string
	if json.Unmarshal(rawBlock, &blockHex) == nil {
		if n, e := strconv.ParseInt(strings.TrimPrefix(blockHex, "0x"), 16, 64); e == nil {
			res.Block = strconv.FormatInt(n, 10)
		} else {
			res.Block = blockHex
		}
	}
	res.OK = true
	return res
}

func (s *ChainStore) CheckChain(chainID int, all bool, probeCount int, reset bool) (map[string]any, error) {
	st, ok := s.GetChain(chainID)
	if !ok {
		return nil, fmt.Errorf("chain %d not found in chainlist", chainID)
	}
	s.mu.Lock()
	n := len(st.Endpoints)
	if n == 0 {
		s.mu.Unlock()
		return nil, fmt.Errorf("chain %d has no usable HTTP RPC endpoints", chainID)
	}
	if reset {
		for _, ep := range st.Endpoints {
			ep.Failures = 0
			ep.ConsecutiveErr = 0
			ep.CooldownUntil = time.Time{}
			ep.LastError = ""
		}
	}
	if all || probeCount <= 0 || probeCount > n {
		probeCount = n
	}
	if probeCount > 60 {
		probeCount = 60
	}
	// choose endpoints: untested/failed first, then rest, starting at StartIdx
	ordered := make([]*Endpoint, 0, n)
	for i := 0; i < n; i++ {
		ep := st.Endpoints[(st.StartIdx+i)%n]
		ordered = append(ordered, ep)
	}
	s.mu.Unlock()
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Failures > ordered[j].Failures
	})
	if probeCount < len(ordered) {
		ordered = ordered[:probeCount]
	}
	results := make([]ProbeResult, len(ordered))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	timeout := s.timeout
	if timeout > 8*time.Second {
		timeout = 8 * time.Second
	}
	for i, ep := range ordered {
		wg.Add(1)
		go func(i int, ep *Endpoint) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), timeout+2*time.Second)
			defer cancel()
			r := probeEndpoint(ctx, ep, chainID, timeout)
			results[i] = r
			s.mu.Lock()
			if r.OK {
				ep.Successes++
				ep.Failures = 0
				ep.ConsecutiveErr = 0
				ep.LastError = ""
				ep.LastLatencyMs = r.LatencyMs
				ep.LastSuccess = time.Now().UTC()
				ep.CooldownUntil = time.Time{}
			} else {
				ep.Failures++
				ep.ConsecutiveErr++
				ep.LastError = r.Error
				ep.LastLatencyMs = r.LatencyMs
				ep.CooldownUntil = time.Now().Add(10 * time.Minute)
			}
			s.mu.Unlock()
		}(i, ep)
	}
	wg.Wait()
	healthy := 0
	var bestBlock string
	var maxBlock int64 = -1
	var maxLatency int64
	for _, r := range results {
		if r.OK {
			healthy++
			if r.LatencyMs > maxLatency {
				maxLatency = r.LatencyMs
			}
			if b, err := strconv.ParseInt(r.Block, 10, 64); err == nil && b > maxBlock {
				maxBlock = b
				bestBlock = r.Block
			}
		}
	}
	s.mu.Lock()
	st.LastChecked = time.Now().UTC()
	if bestBlock != "" {
		st.LatestBlock = bestBlock
	}
	s.mu.Unlock()
	return map[string]any{
		"chain_id":        chainID,
		"chain_name":      st.Chain.Name,
		"ok":              healthy > 0,
		"healthy_count":   healthy,
		"checked_count":   len(results),
		"total_endpoints": n,
		"latest_block":    bestBlock,
		"max_latency_ms":  maxLatency,
		"reset":           reset,
		"endpoints":       results,
		"checked_at":      time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func formatUnits(wei *big.Int, decimals int) string {
	if wei == nil {
		return "0"
	}
	neg := wei.Sign() < 0
	abs := new(big.Int).Abs(wei)
	if decimals <= 0 {
		if neg {
			return "-" + abs.String()
		}
		return abs.String()
	}
	div := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	q, r := new(big.Int).QuoRem(abs, div, new(big.Int))
	frac := r.String()
	if len(frac) < decimals {
		frac = strings.Repeat("0", decimals-len(frac)) + frac
	}
	frac = strings.TrimRight(frac, "0")
	out := q.String()
	if frac != "" {
		out += "." + frac
	}
	if neg {
		out = "-" + out
	}
	return out
}
