package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const chainsSourceURL = "https://chainlist.org/rpcs.json"

type RPCInfo struct {
	URL      string `json:"url"`
	Tracking string `json:"tracking,omitempty"`
}

type Currency struct {
	Name     string `json:"name"`
	Symbol   string `json:"symbol"`
	Decimals int    `json:"decimals"`
}

type Explorer struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Standard string `json:"standard,omitempty"`
}

type Chain struct {
	Name           string     `json:"name"`
	Chain          string     `json:"chain"`
	ChainID        int        `json:"chainId"`
	NetworkID      int        `json:"networkId"`
	ChainSlug      string     `json:"chainSlug,omitempty"`
	ShortName      string     `json:"shortName,omitempty"`
	NativeCurrency Currency   `json:"nativeCurrency"`
	RPC            []RPCInfo  `json:"rpc"`
	Explorers      []Explorer `json:"explorers,omitempty"`
	InfoURL        string     `json:"infoURL,omitempty"`
	IsTestnet      bool       `json:"isTestnet"`
	TVL            float64    `json:"tvl"`
	ENS            *struct {
		Registry string `json:"registry"`
	} `json:"ens,omitempty"`
	Features []any  `json:"features,omitempty"`
	Faucets  any    `json:"faucets,omitempty"`
	Icon     any    `json:"icon,omitempty"`
}

type chainCache struct {
	FetchedAt time.Time `json:"fetched_at"`
	Source    string    `json:"source"`
	Chains    []Chain   `json:"chains"`
}

func httpClientFor(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout}
}

func fetchChains(timeout time.Duration) ([]Chain, error) {
	client := httpClientFor(timeout)
	req, err := http.NewRequest("GET", chainsSourceURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "chaincheck-mcp/1.0 (+https://chainlist.org)")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", chainsSourceURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %d", chainsSourceURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	var chains []Chain
	if err := json.Unmarshal(body, &chains); err != nil {
		return nil, fmt.Errorf("parse chains json: %w", err)
	}
	if len(chains) < 50 {
		return nil, fmt.Errorf("unexpected chain list size: %d", len(chains))
	}
	return chains, nil
}

func loadChainCache(path string, maxAge time.Duration, force bool) ([]Chain, time.Time, string, bool, error) {
	now := time.Now()
	if !force {
		if data, err := os.ReadFile(path); err == nil {
			var c chainCache
			if json.Unmarshal(data, &c) == nil && len(c.Chains) > 0 {
				if maxAge <= 0 || now.Sub(c.FetchedAt) < maxAge {
					return c.Chains, c.FetchedAt, "cache", false, nil
				}
			}
		}
	}
	chains, err := fetchChains(60 * time.Second)
	if err != nil {
		// fall back to stale cache if available
		if data, rerr := os.ReadFile(path); rerr == nil {
			var c chainCache
			if json.Unmarshal(data, &c) == nil && len(c.Chains) > 0 {
				return c.Chains, c.FetchedAt, "stale-cache", false, nil
			}
		}
		return nil, time.Time{}, "", false, err
	}
	c := chainCache{FetchedAt: now.UTC(), Source: chainsSourceURL, Chains: chains}
	if data, err := json.Marshal(c); err == nil {
		_ = os.WriteFile(path, data, 0644)
	}
	return chains, c.FetchedAt, chainsSourceURL, true, nil
}

func cleanRPCs(rpcs []RPCInfo) []RPCInfo {
	seen := make(map[string]bool, len(rpcs))
	out := make([]RPCInfo, 0, len(rpcs))
	for _, r := range rpcs {
		u := strings.TrimSpace(r.URL)
		low := strings.ToLower(u)
		if u == "" || strings.Contains(u, "${") || strings.HasPrefix(low, "wss://") || strings.HasPrefix(low, "ws://") || strings.Contains(u, "<") {
			continue
		}
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			continue
		}
		if seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, RPCInfo{URL: u, Tracking: r.Tracking})
	}
	return out
}
