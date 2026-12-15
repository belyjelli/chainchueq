package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

type gatewayRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type gatewayRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type gatewayRPCResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *gatewayRPCError `json:"error,omitempty"`
}

type gatewayHandler struct{}

func writeGatewayJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeGatewayError(w http.ResponseWriter, status int, id json.RawMessage, code int, msg string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	writeGatewayJSON(w, status, gatewayRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &gatewayRPCError{Code: code, Message: msg},
	})
}

func parseGatewayChainID(r *http.Request) (int, error) {
	path := strings.Trim(r.URL.Path, "/")
	var raw string
	if path == "" {
		raw = r.URL.Query().Get("chain_id")
		if raw == "" {
			raw = r.Header.Get("X-Chain-Id")
		}
	} else {
		parts := strings.Split(path, "/")
		switch {
		case len(parts) == 1:
			raw = parts[0]
		case len(parts) == 2 && (parts[0] == "rpc" || parts[0] == "chain"):
			raw = parts[1]
		default:
			return 0, fmt.Errorf("expected /<chain_id> or /rpc/<chain_id>")
		}
	}
	if raw == "" {
		return 0, fmt.Errorf("chain id missing: use /<chain_id> or /rpc/<chain_id>")
	}
	cid, err := strconv.Atoi(raw)
	if err != nil || cid <= 0 {
		return 0, fmt.Errorf("invalid chain id %q", raw)
	}
	return cid, nil
}

func (g *gatewayHandler) processGatewayRequest(chainID int, raw json.RawMessage) (gatewayRPCResponse, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return gatewayRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &gatewayRPCError{Code: -32700, Message: "empty request"},
		}, false
	}
	var req gatewayRPCRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return gatewayRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &gatewayRPCError{Code: -32700, Message: "parse error: " + err.Error()},
		}, false
	}
	notification := len(req.ID) == 0
	id := req.ID
	if notification {
		id = json.RawMessage("null")
	}
	if req.Method == "" {
		return gatewayRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &gatewayRPCError{Code: -32600, Message: "invalid request: method is required"},
		}, notification
	}
	var params any = []any{}
	if len(req.Params) > 0 && string(bytes.TrimSpace(req.Params)) != "null" {
		params = req.Params
	}
	res, err := store.Call(chainID, req.Method, params, 0, 0)
	if err != nil {
		var appErr *rpcAppError
		if errors.As(err, &appErr) {
			return gatewayRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &gatewayRPCError{Code: appErr.Code, Message: appErr.Message},
			}, notification
		}
		return gatewayRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &gatewayRPCError{Code: -32000, Message: err.Error()},
		}, notification
	}
	return gatewayRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  res.Result,
	}, notification
}

func (g *gatewayHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/health") {
		writeGatewayJSON(w, http.StatusOK, map[string]any{
			"ok": true, "service": "chaincheck-gateway",
			"usage": "POST /<chain_id> or /rpc/<chain_id>",
		})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	chainID, err := parseGatewayChainID(r)
	if err != nil {
		writeGatewayError(w, http.StatusBadRequest, nil, -32602, err.Error())
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeGatewayError(w, http.StatusBadRequest, nil, -32700, "failed to read request body: "+err.Error())
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeGatewayError(w, http.StatusBadRequest, nil, -32700, "empty request body")
		return
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			writeGatewayError(w, http.StatusBadRequest, nil, -32700, "parse error: "+err.Error())
			return
		}
		if len(items) == 0 {
			writeGatewayError(w, http.StatusBadRequest, nil, -32600, "invalid request: empty batch")
			return
		}
		responses := make([]gatewayRPCResponse, 0, len(items))
		for _, item := range items {
			resp, notification := g.processGatewayRequest(chainID, item)
			if !notification {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeGatewayJSON(w, http.StatusOK, responses)
		return
	}
	resp, notification := g.processGatewayRequest(chainID, trimmed)
	if notification {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeGatewayJSON(w, http.StatusOK, resp)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	defaultAddr := os.Getenv("CHAINCHECK_HTTP_ADDR")
	if defaultAddr == "" {
		defaultAddr = "127.0.0.1:8545"
	}
	addr := fs.String("addr", defaultAddr, "HTTP listen address (env CHAINCHECK_HTTP_ADDR, default 127.0.0.1:8545)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	initStore()
	srv := &http.Server{
		Addr:              *addr,
		Handler:           &gatewayHandler{},
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("chaincheck HTTP JSON-RPC gateway listening on http://%s/<chain_id> (health: /healthz)", *addr)
	return srv.ListenAndServe()
}
