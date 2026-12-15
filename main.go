package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const serverVersion = "1.0.0"

var store *ChainStore

func initStore() {
	cachePath := os.Getenv("CHAINCHECK_CACHE")
	if cachePath == "" {
		cachePath = "chains_cache.json"
	}
	customPath := os.Getenv("CHAINCHECK_CUSTOM_RPCS")
	if customPath == "" {
		customPath = filepath.Join(filepath.Dir(cachePath), "custom_endpoints.json")
	}
	timeoutSec := 15
	if v := os.Getenv("CHAINCHECK_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			timeoutSec = n
		}
	}
	chains, fetchedAt, source, _, err := loadChainCache(cachePath, 24*time.Hour, false)
	if err != nil {
		log.Printf("failed to load chainlist: %v", err)
		chains = []Chain{}
	}
	store = NewChainStore(chains, cachePath, customPath, fetchedAt, source, time.Duration(timeoutSec)*time.Second)
	log.Printf("chaincheck started: %d chains, cache=%s custom_rpcs=%s source=%s fetched_at=%s", len(chains), cachePath, customPath, source, fetchedAt.Format(time.RFC3339))
}

func main() {
	log.SetFlags(log.LstdFlags)
	log.SetOutput(os.Stderr)

	if len(os.Args) > 1 && os.Args[1] == "serve" {
		if err := runServe(os.Args[2:]); err != nil {
			log.Fatalf("serve: %v", err)
		}
		return
	}
	initStore()

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1024*1024), 32*1024*1024)
	writer := bufio.NewWriter(os.Stdout)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req mcpRequest
		if err := json.Unmarshal(line, &req); err != nil {
			log.Printf("invalid json input: %v", err)
			continue
		}
		resp := handleRequest(&req)
		if resp == nil {
			continue
		}
		b, err := json.Marshal(resp)
		if err != nil {
			log.Printf("marshal response error: %v", err)
			continue
		}
		writer.Write(b)
		writer.WriteByte('\n')
		writer.Flush()
	}
	if err := scanner.Err(); err != nil {
		log.Printf("stdin error: %v", err)
	}
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func handleRequest(req *mcpRequest) *mcpResponse {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	if isNotification && strings.HasPrefix(req.Method, "notifications/") {
		return nil
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		pv := p.ProtocolVersion
		if pv == "" {
			pv = "2025-06-18"
		}
		return &mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"protocolVersion": pv,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{"name": "chaincheck", "version": serverVersion},
		}}
	case "ping":
		return &mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return &mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": toolDefinitions()}}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return &mcpResponse{JSONRPC: "2.0", ID: req.ID, Error: &mcpError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
		}
		text, isErr := callTool(p.Name, p.Arguments)
		return &mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		}}
	case "resources/list":
		return &mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"resources": []any{}}}
	case "prompts/list":
		return &mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"prompts": []any{}}}
	default:
		if isNotification {
			return nil
		}
		return &mcpResponse{JSONRPC: "2.0", ID: req.ID, Error: &mcpError{Code: -32601, Message: "method not found: " + req.Method}}
	}
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "list_chains",
			"description": "Search the Chainlist chain database (3160+ EVM chains). Returns chainId, name, native currency, RPC count, testnet flag. Use to discover chain_id values.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":            map[string]any{"type": "string", "description": "Case-insensitive search on chain name, short name or chain id"},
					"include_testnets": map[string]any{"type": "boolean", "description": "Include testnets (default false)"},
					"limit":            map[string]any{"type": "integer", "description": "Max results (default 50, max 500)"},
				},
			},
		},
		{
			"name":        "get_chain",
			"description": "Get details for a chain: native currency, explorers, HTTP RPC endpoints and their health state.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id":            map[string]any{"type": "integer", "description": "EVM chain id (e.g. 56 for BSC, 1 for Ethereum)"},
					"include_rpc_details": map[string]any{"type": "boolean", "description": "Include per-endpoint health state (default true)"},
				},
				"required": []string{"chain_id"},
			},
		},
		{
			"name":        "refresh_chains",
			"description": "Force-refresh the Chainlist JSON from https://chainlist.org/rpcs.json and rebuild the endpoint list. Custom endpoints added with add_rpc_endpoint are preserved.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			"name":        "add_rpc_endpoint",
			"description": "Add one or more custom HTTP(S) RPC endpoints for a chain (e.g. a private/paid provider URL). Stored in a separate extras file (custom_endpoints.json, NOT rpcs.json/chains_cache.json), preserved across restarts and refresh_chains, and included in normal rotation/health tracking. Also works for chain ids not present in Chainlist; pass chain_name/native_symbol/native_decimals to label them. By default each endpoint is probed with eth_chainId (must match chain_id) and eth_blockNumber before being added.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id":        map[string]any{"type": "integer", "description": "EVM chain id (Chainlist chain or custom chain)"},
					"url":             map[string]any{"type": "string", "description": "Single custom RPC endpoint URL (http:// or https://)"},
					"urls":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Multiple custom RPC endpoint URLs"},
					"verify":          map[string]any{"type": "boolean", "description": "Probe each endpoint (chain id + block number) before adding (default true)"},
					"chain_name":      map[string]any{"type": "string", "description": "Optional name for a chain not present in Chainlist"},
					"native_symbol":   map[string]any{"type": "string", "description": "Optional native currency symbol for a custom chain (default ETH)"},
					"native_decimals": map[string]any{"type": "integer", "description": "Optional native currency decimals for a custom chain (default 18)"},
					"is_testnet":      map[string]any{"type": "boolean", "description": "Optional testnet flag for a custom chain"},
				},
				"required": []string{"chain_id"},
			},
		},
		{
			"name":        "list_custom_rpc_endpoints",
			"description": "List custom/extra RPC endpoints managed outside rpcs.json (all chains, or filter by chain_id), including the extras file path, chain source, and live health/cooldown state.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id": map[string]any{"type": "integer", "description": "Optional EVM chain id filter"},
				},
			},
		},
		{
			"name":        "update_rpc_endpoint",
			"description": "Replace the URL of a custom RPC endpoint managed outside rpcs.json. Optionally probes the new URL first (chain id + block number), resets its health state after update, and persists atomically.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id": map[string]any{"type": "integer", "description": "EVM chain id"},
					"url":      map[string]any{"type": "string", "description": "Existing custom endpoint URL to replace"},
					"new_url":  map[string]any{"type": "string", "description": "New custom endpoint URL"},
					"verify":   map[string]any{"type": "boolean", "description": "Probe new URL before applying (default true)"},
				},
				"required": []string{"chain_id", "url", "new_url"},
			},
		},
		{
			"name":        "remove_rpc_endpoint",
			"description": "Remove a custom RPC endpoint (previously added with add_rpc_endpoint) from a chain. Built-in Chainlist endpoints cannot be removed. For a custom-only chain, removing its last endpoint also removes that synthetic chain.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id": map[string]any{"type": "integer", "description": "EVM chain id"},
					"url":      map[string]any{"type": "string", "description": "Custom RPC endpoint URL to remove"},
				},
				"required": []string{"chain_id", "url"},
			},
		},
		{
			"name":        "check_chain",
			"description": "Probe RPC endpoints for a chain (eth_chainId + eth_blockNumber), verify chain id, update health state and optionally reconnect/reset failed endpoints.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id":    map[string]any{"type": "integer", "description": "EVM chain id"},
					"all":         map[string]any{"type": "boolean", "description": "Probe all endpoints (default false; probes probe_count endpoints, prioritizing failed ones)"},
					"probe_count": map[string]any{"type": "integer", "description": "Number of endpoints to probe (default 6, max 60)"},
					"reset":       map[string]any{"type": "boolean", "description": "Reset failure/cooldown state before probing (same as reconnect_chain)"},
				},
				"required": []string{"chain_id"},
			},
		},
		{
			"name":        "reconnect_chain",
			"description": "Reset failure/cooldown state for a chain and re-probe its RPC endpoints to recover failed connections.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id":    map[string]any{"type": "integer", "description": "EVM chain id"},
					"all":         map[string]any{"type": "boolean", "description": "Probe all endpoints (default false)"},
					"probe_count": map[string]any{"type": "integer", "description": "Number of endpoints to probe (default 10)"},
				},
				"required": []string{"chain_id"},
			},
		},
		{
			"name":        "rpc_call",
			"description": "Execute any JSON-RPC method on a chain with automatic RPC endpoint rotation, retry, and failed-endpoint cooldown/reconnect.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id":     map[string]any{"type": "integer", "description": "EVM chain id"},
					"method":       map[string]any{"type": "string", "description": "JSON-RPC method, e.g. eth_blockNumber, eth_getLogs, eth_getTransactionByHash"},
					"params":       map[string]any{"type": "array", "description": "JSON-RPC params array (default [])"},
					"timeout_ms":   map[string]any{"type": "integer", "description": "Per-attempt timeout in ms (default 15000)"},
					"max_attempts": map[string]any{"type": "integer", "description": "Max RPC endpoints to try (default 10)"},
				},
				"required": []string{"chain_id", "method"},
			},
		},
		{
			"name":        "call_contract",
			"description": "eth_call a contract. Either pass raw hex `data`, or pass `method` signature (e.g. 'balanceOf(address)') + `args` for ABI encoding. Optional `outputs` decodes the result.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id": map[string]any{"type": "integer"},
					"to":       map[string]any{"type": "string", "description": "Contract address"},
					"data":     map[string]any{"type": "string", "description": "Raw calldata hex (0x...)"},
					"method":   map[string]any{"type": "string", "description": "Solidity function signature, e.g. balanceOf(address)"},
					"args":     map[string]any{"type": "array", "description": "Arguments for method signature"},
					"outputs":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional ABI output types, e.g. ['uint256'] or ['address','uint256']"},
					"from":     map[string]any{"type": "string", "description": "Optional from address"},
					"block":    map[string]any{"description": "Block number or tag (default 'latest')"},
				},
				"required": []string{"chain_id", "to"},
			},
		},
		{
			"name":        "get_balance",
			"description": "Get native token balance for an address on a chain (returns wei, hex, formatted amount).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id": map[string]any{"type": "integer"},
					"address":  map[string]any{"type": "string"},
					"block":    map[string]any{"description": "Block number or tag (default 'latest')"},
				},
				"required": []string{"chain_id", "address"},
			},
		},
		{
			"name":        "get_code",
			"description": "Get bytecode for an address; reports bytecode size, whether it is a contract, and EIP-7702 delegation target if applicable.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id": map[string]any{"type": "integer"},
					"address":  map[string]any{"type": "string"},
					"block":    map[string]any{"description": "Block number or tag (default 'latest')"},
				},
				"required": []string{"chain_id", "address"},
			},
		},
		{
			"name":        "get_storage_at",
			"description": "Read a storage slot of an address (eth_getStorageAt).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain_id": map[string]any{"type": "integer"},
					"address":  map[string]any{"type": "string"},
					"slot":     map[string]any{"type": "string", "description": "Storage slot as hex (0x...) or decimal integer"},
					"block":    map[string]any{"description": "Block number or tag (default 'latest')"},
				},
				"required": []string{"chain_id", "address", "slot"},
			},
		},
	}
}

func decodeArgs(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func argInt(m map[string]any, key string, def int) (int, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	switch t := v.(type) {
	case json.Number:
		n, err := strconv.Atoi(t.String())
		if err != nil {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		return n, nil
	case float64:
		return int(t), nil
	case string:
		n, err := strconv.Atoi(t)
		if err != nil {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("%s must be an integer", key)
	}
}

func argString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func argBool(m map[string]any, key string, def bool) bool {
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

func blockTag(m map[string]any) string {
	v, ok := m["block"]
	if !ok || v == nil {
		return "latest"
	}
	switch t := v.(type) {
	case string:
		if strings.HasPrefix(t, "0x") || t == "latest" || t == "earliest" || t == "pending" || t == "safe" || t == "finalized" {
			return t
		}
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return fmt.Sprintf("0x%x", n)
		}
		return t
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return fmt.Sprintf("0x%x", n)
		}
	case float64:
		return fmt.Sprintf("0x%x", int64(t))
	}
	return "latest"
}

func jsonText(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func callTool(name string, rawArgs json.RawMessage) (string, bool) {
	args, err := decodeArgs(rawArgs)
	if err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	text, err := dispatchTool(name, args)
	if err != nil {
		return "error: " + err.Error(), true
	}
	return text, false
}

func dispatchTool(name string, args map[string]any) (string, error) {
	switch name {
	case "list_chains":
		query := strings.ToLower(strings.TrimSpace(argString(args, "query")))
		includeTestnets := argBool(args, "include_testnets", false)
		limit, _ := argInt(args, "limit", 50)
		if limit <= 0 {
			limit = 50
		}
		if limit > 500 {
			limit = 500
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		out := make([]map[string]any, 0, minInt(limit, len(store.order)))
		total := 0
		for _, id := range store.order {
			st := store.chains[id]
			c := st.Chain
			if !includeTestnets && c.IsTestnet {
				continue
			}
			if query != "" {
				idStr := strconv.Itoa(c.ChainID)
				hay := strings.ToLower(c.Name + " " + c.Chain + " " + c.ShortName + " " + c.ChainSlug + " " + idStr)
				if !strings.Contains(hay, query) {
					continue
				}
			}
			total++
			if len(out) < limit {
				out = append(out, map[string]any{
					"chain_id":   c.ChainID,
					"name":       c.Name,
					"chain":      c.Chain,
					"short_name": c.ShortName,
					"chain_slug": c.ChainSlug,
					"is_testnet": c.IsTestnet,
					"rpc_count":  len(st.Endpoints),
					"native":     c.NativeCurrency,
					"tvl":        c.TVL,
				})
			}
		}
		return jsonText(map[string]any{"total_matched": total, "returned": len(out), "chains": out}), nil

	case "get_chain":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		st, ok := store.GetChain(cid)
		if !ok {
			return "", fmt.Errorf("chain %d not found in chainlist", cid)
		}
		details := argBool(args, "include_rpc_details", true)
		store.mu.Lock()
		healthy, failed, cooling := 0, 0, 0
		now := time.Now()
		for _, ep := range st.Endpoints {
			if ep.Successes > 0 && ep.ConsecutiveErr == 0 {
				healthy++
			}
			if ep.Failures > 0 && ep.ConsecutiveErr > 0 {
				failed++
			}
			if now.Before(ep.CooldownUntil) {
				cooling++
			}
		}
		res := map[string]any{
			"chain_id":        st.Chain.ChainID,
			"name":            st.Chain.Name,
			"chain":           st.Chain.Chain,
			"short_name":      st.Chain.ShortName,
			"chain_slug":      st.Chain.ChainSlug,
			"native_currency": st.Chain.NativeCurrency,
			"is_testnet":      st.Chain.IsTestnet,
			"info_url":        st.Chain.InfoURL,
			"explorers":       st.Chain.Explorers,
			"rpc_count":       len(st.Endpoints),
			"latest_block":    st.LatestBlock,
			"last_checked":    st.LastChecked,
			"endpoint_health": map[string]any{"healthy": healthy, "failed": failed, "cooling_down": cooling},
			"fetched_at":      store.fetchedAt,
			"chains_source":   store.source,
			"custom_chain":    st.Custom,
		}
		if details {
			eps := make([]map[string]any, 0, len(st.Endpoints))
			for _, ep := range st.Endpoints {
				eps = append(eps, map[string]any{
					"url": ep.URL, "tracking": ep.Tracking, "custom": ep.Custom, "successes": ep.Successes,
					"consecutive_errors": ep.ConsecutiveErr, "last_error": ep.LastError,
					"last_latency_ms": ep.LastLatencyMs, "last_success": ep.LastSuccess,
					"cooldown_until": ep.CooldownUntil,
				})
			}
			res["rpc_endpoints"] = eps
		}
		store.mu.Unlock()
		return jsonText(res), nil

	case "refresh_chains":
		n, fetchedAt, source, err := store.Refresh()
		if err != nil {
			return "", err
		}
		return jsonText(map[string]any{"ok": true, "chains": n, "fetched_at": fetchedAt.Format(time.RFC3339), "source": source}), nil

	case "add_rpc_endpoint":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		var urls []string
		if u := argString(args, "url"); u != "" {
			urls = append(urls, u)
		}
		if v, ok := args["urls"]; ok && v != nil {
			arr, ok := v.([]any)
			if !ok {
				return "", fmt.Errorf("urls must be an array")
			}
			for _, x := range arr {
				urls = append(urls, fmt.Sprintf("%v", x))
			}
		}
		if len(urls) == 0 {
			return "", fmt.Errorf("url or urls is required")
		}
		verify := argBool(args, "verify", true)
		meta := &CustomChainInput{
			Name:      argString(args, "chain_name"),
			Symbol:    argString(args, "native_symbol"),
			Decimals:  18,
			IsTestnet: argBool(args, "is_testnet", false),
		}
		if v, err := argInt(args, "native_decimals", 18); err == nil && v > 0 {
			meta.Decimals = v
		}
		results, err := store.AddRPCEndpoints(cid, urls, verify, meta)
		if err != nil {
			return "", err
		}
		added := 0
		for _, r := range results {
			if r.Added {
				added++
			}
		}
		return jsonText(map[string]any{
			"ok": added > 0, "chain_id": cid, "added_count": added,
			"requested_count": len(urls), "verified": verify,
			"source_file": store.customPath, "results": results,
		}), nil

	case "list_custom_rpc_endpoints":
		cid, _ := argInt(args, "chain_id", 0)
		items := store.ListCustomEndpoints(cid)
		return jsonText(map[string]any{
			"ok": true, "chain_id": cid, "count": len(items),
			"source_file": store.customPath, "endpoints": items,
		}), nil

	case "update_rpc_endpoint":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		oldURL := argString(args, "url")
		newURL := argString(args, "new_url")
		if oldURL == "" || newURL == "" {
			return "", fmt.Errorf("url and new_url are required")
		}
		verify := argBool(args, "verify", true)
		res, err := store.UpdateRPCEndpoint(cid, oldURL, newURL, verify)
		if err != nil {
			return "", err
		}
		return jsonText(res), nil

	case "remove_rpc_endpoint":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		u := argString(args, "url")
		if u == "" {
			return "", fmt.Errorf("url is required")
		}
		res, err := store.RemoveRPCEndpoint(cid, u)
		if err != nil {
			return "", err
		}
		return jsonText(res), nil

	case "check_chain", "reconnect_chain":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		all := argBool(args, "all", false)
		defProbe := 6
		reset := argBool(args, "reset", false)
		if name == "reconnect_chain" {
			defProbe = 10
			reset = true
		}
		probeCount, _ := argInt(args, "probe_count", defProbe)
		res, err := store.CheckChain(cid, all, probeCount, reset)
		if err != nil {
			return "", err
		}
		return jsonText(res), nil

	case "rpc_call":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		method := argString(args, "method")
		if method == "" {
			return "", fmt.Errorf("method is required")
		}
		var params any = []any{}
		if v, ok := args["params"]; ok && v != nil {
			params = v
		}
		timeoutMs, _ := argInt(args, "timeout_ms", 0)
		timeout := time.Duration(timeoutMs) * time.Millisecond
		maxAttempts, _ := argInt(args, "max_attempts", 10)
		r, err := store.Call(cid, method, params, timeout, maxAttempts)
		if err != nil {
			out := map[string]any{"ok": false, "error": err.Error()}
			if r != nil {
				out["chain_id"] = r.ChainID
				out["chain_name"] = r.ChainName
				out["attempts"] = r.Attempts
				out["attempt_log"] = r.AttemptLog
			}
			b, _ := json.MarshalIndent(out, "", "  ")
			return "", fmt.Errorf("rpc call failed: %s", string(b))
		}
		// embed raw result as JSON value
		var resultVal any
		if err := json.Unmarshal(r.Result, &resultVal); err != nil {
			resultVal = string(r.Result)
		}
		return jsonText(map[string]any{
			"ok": true, "chain_id": r.ChainID, "chain_name": r.ChainName,
			"endpoint": r.Endpoint, "latency_ms": r.LatencyMs, "attempts": r.Attempts,
			"attempt_log": r.AttemptLog, "result": resultVal,
		}), nil

	case "call_contract":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		to := argString(args, "to")
		if to == "" {
			return "", fmt.Errorf("to is required")
		}
		data := argString(args, "data")
		if data == "" {
			method := argString(args, "method")
			if method == "" {
				return "", fmt.Errorf("either data or method is required")
			}
			var callArgs []any
			if v, ok := args["args"]; ok && v != nil {
				if arr, ok := v.([]any); ok {
					callArgs = arr
				} else {
					return "", fmt.Errorf("args must be an array")
				}
			}
			if strings.HasPrefix(method, "0x") && !strings.Contains(method, "(") {
				data = method
			} else {
				data, err = encodeABI(method, callArgs)
				if err != nil {
					return "", err
				}
			}
		}
		callObj := map[string]any{"to": to, "data": data}
		if from := argString(args, "from"); from != "" {
			callObj["from"] = from
		}
		block := blockTag(args)
		r, err := store.Call(cid, "eth_call", []any{callObj, block}, 0, 10)
		if err != nil {
			return "", err
		}
		var resultHex string
		_ = json.Unmarshal(r.Result, &resultHex)
		out := map[string]any{
			"ok": true, "chain_id": cid, "to": to, "data": data, "block": block,
			"endpoint": r.Endpoint, "latency_ms": r.LatencyMs, "attempts": r.Attempts,
			"result": resultHex,
		}
		if v, ok := args["outputs"]; ok && v != nil {
			if arr, ok := v.([]any); ok {
				outputs := make([]string, 0, len(arr))
				for _, x := range arr {
					outputs = append(outputs, fmt.Sprintf("%v", x))
				}
				decoded, derr := decodeABI(outputs, resultHex)
				if derr != nil {
					out["decode_error"] = derr.Error()
				} else {
					out["decoded"] = decoded
					named := map[string]any{}
					for i, val := range decoded {
						named[fmt.Sprintf("%d", i)] = val
					}
					out["decoded_by_index"] = named
				}
			}
		}
		return jsonText(out), nil

	case "get_balance":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		addr := argString(args, "address")
		if addr == "" {
			return "", fmt.Errorf("address is required")
		}
		block := blockTag(args)
		r, err := store.Call(cid, "eth_getBalance", []any{addr, block}, 0, 10)
		if err != nil {
			return "", err
		}
		var hexVal string
		_ = json.Unmarshal(r.Result, &hexVal)
		wei := new(big.Int)
		wei.SetString(strings.TrimPrefix(hexVal, "0x"), 16)
		decimals := 18
		symbol := ""
		name := ""
		if st, ok := store.GetChain(cid); ok {
			decimals = st.Chain.NativeCurrency.Decimals
			symbol = st.Chain.NativeCurrency.Symbol
			name = st.Chain.NativeCurrency.Name
		}
		return jsonText(map[string]any{
			"ok": true, "chain_id": cid, "address": addr, "block": block,
			"endpoint": r.Endpoint, "wei": wei.String(), "hex": hexVal,
			"formatted": formatUnits(wei, decimals), "symbol": symbol, "native_name": name, "decimals": decimals,
		}), nil

	case "get_code":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		addr := argString(args, "address")
		if addr == "" {
			return "", fmt.Errorf("address is required")
		}
		block := blockTag(args)
		r, err := store.Call(cid, "eth_getCode", []any{addr, block}, 0, 10)
		if err != nil {
			return "", err
		}
		var code string
		_ = json.Unmarshal(r.Result, &code)
		h := strings.TrimPrefix(code, "0x")
		size := len(h) / 2
		out := map[string]any{
			"ok": true, "chain_id": cid, "address": addr, "block": block,
			"endpoint": r.Endpoint, "size_bytes": size, "is_contract": size > 0, "code": code,
		}
		if strings.HasPrefix(strings.ToLower(h), "ef0100") && len(h) >= 46 {
			out["is_eip7702_delegation"] = true
			out["delegated_to"] = "0x" + strings.ToLower(h[6:46])
		}
		return jsonText(out), nil

	case "get_storage_at":
		cid, err := argInt(args, "chain_id", 0)
		if err != nil || cid == 0 {
			return "", fmt.Errorf("chain_id is required")
		}
		addr := argString(args, "address")
		slot := argString(args, "slot")
		if addr == "" || slot == "" {
			return "", fmt.Errorf("address and slot are required")
		}
		if !strings.HasPrefix(slot, "0x") && !strings.HasPrefix(slot, "0X") {
			if n, ok := new(big.Int).SetString(slot, 10); ok {
				slot = "0x" + hex.EncodeToString(n.Bytes())
			}
		}
		block := blockTag(args)
		r, err := store.Call(cid, "eth_getStorageAt", []any{addr, slot, block}, 0, 10)
		if err != nil {
			return "", err
		}
		var val string
		_ = json.Unmarshal(r.Result, &val)
		return jsonText(map[string]any{"ok": true, "chain_id": cid, "address": addr, "slot": slot, "block": block, "endpoint": r.Endpoint, "value": val}), nil
	}
	return "", fmt.Errorf("unknown tool: %s", name)
}
