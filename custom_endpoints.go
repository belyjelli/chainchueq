package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// CustomEndpoint is an RPC URL added by the user via add_rpc_endpoint.
// It is stored separately from the Chainlist cache/rpcs.json so it survives
// refreshes, restarts, and manual edits to the extras file.
type CustomEndpoint struct {
	ChainID   int       `json:"chain_id"`
	URL       string    `json:"url"`
	Tracking  string    `json:"tracking,omitempty"`
	AddedAt   time.Time `json:"added_at"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// CustomChainMeta persists minimal metadata for chains that are not present in
// Chainlist but have custom endpoints configured.
type CustomChainMeta struct {
	ChainID   int    `json:"chain_id"`
	Name      string `json:"name"`
	Symbol    string `json:"symbol"`
	Decimals  int    `json:"decimals"`
	IsTestnet bool   `json:"is_testnet,omitempty"`
}

type CustomChainInput struct {
	Name      string
	Symbol    string
	Decimals  int
	IsTestnet bool
}

type customEndpointFile struct {
	Version   int               `json:"version"`
	Chains    []CustomChainMeta `json:"chains,omitempty"`
	Endpoints []CustomEndpoint  `json:"endpoints"`
}

type AddEndpointResult struct {
	URL     string       `json:"url"`
	Added   bool         `json:"added"`
	Probe   *ProbeResult `json:"probe,omitempty"`
	Error   string       `json:"error,omitempty"`
	Message string       `json:"message,omitempty"`
}

func loadCustomEndpoints(path string) (map[int][]CustomEndpoint, map[int]CustomChainMeta) {
	custom := make(map[int][]CustomEndpoint)
	chains := make(map[int]CustomChainMeta)
	if path == "" {
		return custom, chains
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("failed to read custom endpoints %s: %v", path, err)
		}
		return custom, chains
	}
	var f customEndpointFile
	if err := json.Unmarshal(data, &f); err != nil {
		log.Printf("failed to parse custom endpoints %s: %v", path, err)
		return custom, chains
	}
	for _, cm := range f.Chains {
		if cm.ChainID <= 0 {
			continue
		}
		if strings.TrimSpace(cm.Name) == "" {
			cm.Name = fmt.Sprintf("Custom Chain %d", cm.ChainID)
		}
		if strings.TrimSpace(cm.Symbol) == "" {
			cm.Symbol = "ETH"
		}
		if cm.Decimals <= 0 {
			cm.Decimals = 18
		}
		chains[cm.ChainID] = cm
	}
	seen := make(map[string]bool)
	for _, ce := range f.Endpoints {
		if ce.ChainID <= 0 {
			continue
		}
		u, err := normalizeRPCURL(ce.URL)
		if err != nil {
			log.Printf("ignoring invalid custom endpoint for chain %d: %v", ce.ChainID, err)
			continue
		}
		key := fmt.Sprintf("%d|%s", ce.ChainID, u)
		if seen[key] {
			continue
		}
		seen[key] = true
		ce.URL = u
		custom[ce.ChainID] = append(custom[ce.ChainID], ce)
	}
	return custom, chains
}

func cloneCustom(custom map[int][]CustomEndpoint) map[int][]CustomEndpoint {
	out := make(map[int][]CustomEndpoint, len(custom))
	for cid, list := range custom {
		cp := make([]CustomEndpoint, len(list))
		copy(cp, list)
		out[cid] = cp
	}
	return out
}

func cloneCustomChains(chains map[int]CustomChainMeta) map[int]CustomChainMeta {
	out := make(map[int]CustomChainMeta, len(chains))
	for cid, meta := range chains {
		out[cid] = meta
	}
	return out
}

func saveCustomEndpoints(path string, custom map[int][]CustomEndpoint, chains map[int]CustomChainMeta) error {
	if path == "" {
		return nil
	}
	f := customEndpointFile{Version: 2}
	cids := make([]int, 0, len(custom))
	for cid := range custom {
		cids = append(cids, cid)
	}
	sort.Ints(cids)
	for _, cid := range cids {
		list := append([]CustomEndpoint(nil), custom[cid]...)
		sort.SliceStable(list, func(i, j int) bool { return list[i].URL < list[j].URL })
		f.Endpoints = append(f.Endpoints, list...)
	}
	ccids := make([]int, 0, len(chains))
	for cid := range chains {
		ccids = append(ccids, cid)
	}
	sort.Ints(ccids)
	for _, cid := range ccids {
		f.Chains = append(f.Chains, chains[cid])
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".custom_endpoints-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// applyCustomEndpoints appends persisted custom endpoints to newly built chain
// states and creates synthetic chains for custom-only chain ids. It is called
// from setChains so refresh_chains keeps custom entries.
func (s *ChainStore) applyCustomEndpoints(m map[int]*ChainState) {
	for cid, meta := range s.customChains {
		if _, ok := m[cid]; ok {
			continue
		}
		c := Chain{
			Name:           meta.Name,
			Chain:          meta.Symbol,
			ChainID:        cid,
			NetworkID:      cid,
			ChainSlug:      fmt.Sprintf("custom-%d", cid),
			ShortName:      strings.ToLower(meta.Symbol),
			NativeCurrency: Currency{Name: meta.Symbol, Symbol: meta.Symbol, Decimals: meta.Decimals},
			IsTestnet:      meta.IsTestnet,
		}
		m[cid] = &ChainState{Chain: c, Custom: true}
	}
	for cid, list := range s.custom {
		st, ok := m[cid]
		if !ok {
			continue
		}
		seen := make(map[string]bool, len(st.Endpoints))
		for _, ep := range st.Endpoints {
			seen[ep.URL] = true
		}
		for _, ce := range list {
			if seen[ce.URL] {
				continue
			}
			seen[ce.URL] = true
			st.Chain.RPC = append(st.Chain.RPC, RPCInfo{URL: ce.URL, Tracking: ce.Tracking})
			st.Endpoints = append(st.Endpoints, &Endpoint{
				URL:      ce.URL,
				Tracking: ce.Tracking,
				Custom:   true,
			})
		}
	}
}

func (s *ChainStore) AddRPCEndpoints(chainID int, rawURLs []string, verify bool, meta *CustomChainInput) ([]AddEndpointResult, error) {
	if chainID <= 0 {
		return nil, fmt.Errorf("chain_id must be positive")
	}

	results := make([]AddEndpointResult, 0, len(rawURLs))
	type candidate struct {
		url       string
		resultIdx int
	}
	var candidates []candidate

	s.mu.Lock()
	existing := make(map[string]bool)
	if st, ok := s.chains[chainID]; ok {
		for _, ep := range st.Endpoints {
			existing[ep.URL] = true
		}
	}
	seenInput := make(map[string]bool)
	s.mu.Unlock()

	for _, raw := range rawURLs {
		res := AddEndpointResult{URL: raw}
		u, err := normalizeRPCURL(raw)
		if err != nil {
			res.Error = err.Error()
			results = append(results, res)
			continue
		}
		res.URL = u
		if seenInput[u] {
			res.Error = "duplicate URL in request"
			results = append(results, res)
			continue
		}
		seenInput[u] = true
		if existing[u] {
			res.Error = "endpoint already exists for this chain"
			results = append(results, res)
			continue
		}
		results = append(results, res)
		candidates = append(candidates, candidate{url: u, resultIdx: len(results) - 1})
	}

	if verify && len(candidates) > 0 {
		timeout := s.timeout
		if timeout <= 0 || timeout > 8*time.Second {
			timeout = 8 * time.Second
		}
		for _, cand := range candidates {
			ctx, cancel := context.WithTimeout(context.Background(), timeout+2*time.Second)
			probe := probeEndpoint(ctx, &Endpoint{URL: cand.url}, chainID, timeout)
			cancel()
			results[cand.resultIdx].Probe = &probe
			if !probe.OK {
				results[cand.resultIdx].Error = "probe failed: " + probe.Error
			}
		}
	}

	// Build the set of URLs that passed validation/probing.
	addURLs := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		r := results[cand.resultIdx]
		if r.Probe != nil && !r.Probe.OK {
			continue
		}
		addURLs = append(addURLs, cand.url)
	}
	if len(addURLs) == 0 {
		return results, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	st, chainKnown := s.chains[chainID]
	// Re-check duplicates after probing in case another request added one.
	nowExisting := make(map[string]bool)
	if chainKnown {
		for _, ep := range st.Endpoints {
			nowExisting[ep.URL] = true
		}
	}
	updatedCustom := cloneCustom(s.custom)
	updatedChains := cloneCustomChains(s.customChains)
	if !chainKnown {
		if _, ok := updatedChains[chainID]; !ok {
			name := ""
			symbol := ""
			decimals := 18
			isTestnet := false
			if meta != nil {
				name = strings.TrimSpace(meta.Name)
				symbol = strings.TrimSpace(meta.Symbol)
				if meta.Decimals > 0 {
					decimals = meta.Decimals
				}
				isTestnet = meta.IsTestnet
			}
			if name == "" {
				name = fmt.Sprintf("Custom Chain %d", chainID)
			}
			if symbol == "" {
				symbol = "ETH"
			}
			updatedChains[chainID] = CustomChainMeta{
				ChainID: chainID, Name: name, Symbol: symbol,
				Decimals: decimals, IsTestnet: isTestnet,
			}
		}
	}
	var toAppend []CustomEndpoint
	now := time.Now().UTC()
	for _, cand := range candidates {
		r := results[cand.resultIdx]
		if r.Probe != nil && !r.Probe.OK {
			continue
		}
		if nowExisting[cand.url] {
			results[cand.resultIdx].Error = "endpoint already exists for this chain"
			continue
		}
		nowExisting[cand.url] = true
		toAppend = append(toAppend, CustomEndpoint{
			ChainID: chainID,
			URL:     cand.url,
			AddedAt: now,
		})
	}
	if len(toAppend) == 0 {
		return results, nil
	}
	for _, ce := range toAppend {
		updatedCustom[chainID] = append(updatedCustom[chainID], ce)
	}
	if err := saveCustomEndpoints(s.customPath, updatedCustom, updatedChains); err != nil {
		return nil, fmt.Errorf("failed to persist custom endpoints: %w", err)
	}
	s.custom = updatedCustom
	s.customChains = updatedChains
	if !chainKnown {
		meta := updatedChains[chainID]
		c := Chain{
			Name:           meta.Name,
			Chain:          meta.Symbol,
			ChainID:        chainID,
			NetworkID:      chainID,
			ChainSlug:      fmt.Sprintf("custom-%d", chainID),
			ShortName:      strings.ToLower(meta.Symbol),
			NativeCurrency: Currency{Name: meta.Symbol, Symbol: meta.Symbol, Decimals: meta.Decimals},
			IsTestnet:      meta.IsTestnet,
		}
		st = &ChainState{Chain: c, Custom: true}
		s.chains[chainID] = st
		s.order = append(s.order, chainID)
		sort.Ints(s.order)
	}
	baseIdx := len(st.Endpoints) + 1
	for i, ce := range toAppend {
		st.Endpoints = append(st.Endpoints, &Endpoint{
			URL:      ce.URL,
			Tracking: ce.Tracking,
			Custom:   true,
		})
		st.Chain.RPC = append(st.Chain.RPC, RPCInfo{URL: ce.URL, Tracking: ce.Tracking})
		for _, cand := range candidates {
			if cand.url == ce.URL {
				results[cand.resultIdx].Added = true
				results[cand.resultIdx].Message = fmt.Sprintf("added (endpoint #%d)", baseIdx+i)
				break
			}
		}
	}
	return results, nil
}

func (s *ChainStore) RemoveRPCEndpoint(chainID int, rawURL string) (map[string]any, error) {
	u, err := normalizeRPCURL(rawURL)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.chains[chainID]
	if !ok {
		return nil, fmt.Errorf("chain %d not found in chainlist or custom endpoints", chainID)
	}
	isCustom := false
	for _, ce := range s.custom[chainID] {
		if ce.URL == u {
			isCustom = true
			break
		}
	}
	if !isCustom {
		for _, ep := range st.Endpoints {
			if ep.URL == u {
				return nil, fmt.Errorf("endpoint %s is a built-in Chainlist endpoint and cannot be removed; only custom endpoints can be removed", u)
			}
		}
		return nil, fmt.Errorf("custom endpoint %s not found for chain %d", u, chainID)
	}
	updatedCustom := cloneCustom(s.custom)
	updatedChains := cloneCustomChains(s.customChains)
	list := updatedCustom[chainID][:0]
	for _, ce := range s.custom[chainID] {
		if ce.URL != u {
			list = append(list, ce)
		}
	}
	if len(list) == 0 {
		delete(updatedCustom, chainID)
	} else {
		updatedCustom[chainID] = list
	}
	remainingEndpoints := 0
	for _, ep := range st.Endpoints {
		if ep.URL != u {
			remainingEndpoints++
		}
	}
	removeSyntheticChain := st.Custom && remainingEndpoints == 0
	if removeSyntheticChain {
		delete(updatedChains, chainID)
	}
	if err := saveCustomEndpoints(s.customPath, updatedCustom, updatedChains); err != nil {
		return nil, fmt.Errorf("failed to persist custom endpoints: %w", err)
	}
	s.custom = updatedCustom
	s.customChains = updatedChains
	eps := st.Endpoints[:0]
	for _, ep := range st.Endpoints {
		if ep.URL != u {
			eps = append(eps, ep)
		}
	}
	st.Endpoints = eps
	rpcs := st.Chain.RPC[:0]
	for _, r := range st.Chain.RPC {
		if r.URL != u {
			rpcs = append(rpcs, r)
		}
	}
	st.Chain.RPC = rpcs
	if removeSyntheticChain {
		delete(s.chains, chainID)
		newOrder := s.order[:0]
		for _, id := range s.order {
			if id != chainID {
				newOrder = append(newOrder, id)
			}
		}
		s.order = newOrder
	} else if len(st.Endpoints) == 0 {
		st.StartIdx = 0
	} else {
		st.StartIdx = st.StartIdx % len(st.Endpoints)
	}
	return map[string]any{
		"ok":                true,
		"chain_id":          chainID,
		"chain_name":        st.Chain.Name,
		"removed":           u,
		"remaining_count":   remainingEndpoints,
		"chain_was_removed": removeSyntheticChain,
	}, nil
}

func (s *ChainStore) UpdateRPCEndpoint(chainID int, oldRaw, newRaw string, verify bool) (map[string]any, error) {
	oldU, err := normalizeRPCURL(oldRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid existing url: %v", err)
	}
	newU, err := normalizeRPCURL(newRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid new_url: %v", err)
	}
	if oldU == newU {
		return nil, fmt.Errorf("new_url must be different from url")
	}
	s.mu.Lock()
	st, ok := s.chains[chainID]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("chain %d not found", chainID)
	}
	found := false
	for _, ce := range s.custom[chainID] {
		if ce.URL == oldU {
			found = true
			break
		}
	}
	if !found {
		s.mu.Unlock()
		return nil, fmt.Errorf("custom endpoint %s not found for chain %d", oldU, chainID)
	}
	for _, ep := range st.Endpoints {
		if ep.URL == newU {
			s.mu.Unlock()
			return nil, fmt.Errorf("endpoint %s already exists for chain %d", newU, chainID)
		}
	}
	s.mu.Unlock()

	if verify {
		timeout := s.timeout
		if timeout <= 0 || timeout > 8*time.Second {
			timeout = 8 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout+2*time.Second)
		probe := probeEndpoint(ctx, &Endpoint{URL: newU}, chainID, timeout)
		cancel()
		if !probe.OK {
			return nil, fmt.Errorf("probe failed for %s: %s", newU, probe.Error)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok = s.chains[chainID]
	if !ok {
		return nil, fmt.Errorf("chain %d not found", chainID)
	}
	for _, ep := range st.Endpoints {
		if ep.URL == newU {
			return nil, fmt.Errorf("endpoint %s already exists for chain %d", newU, chainID)
		}
	}
	updatedCustom := cloneCustom(s.custom)
	updated := false
	now := time.Now().UTC()
	for i := range updatedCustom[chainID] {
		ce := &updatedCustom[chainID][i]
		if ce.URL == oldU {
			ce.URL = newU
			ce.UpdatedAt = now
			updated = true
			break
		}
	}
	if !updated {
		return nil, fmt.Errorf("custom endpoint %s not found for chain %d", oldU, chainID)
	}
	if err := saveCustomEndpoints(s.customPath, updatedCustom, s.customChains); err != nil {
		return nil, fmt.Errorf("failed to persist custom endpoints: %w", err)
	}
	s.custom = updatedCustom
	for _, ep := range st.Endpoints {
		if ep.URL == oldU {
			ep.URL = newU
			ep.Failures = 0
			ep.ConsecutiveErr = 0
			ep.Successes = 0
			ep.LastError = ""
			ep.LastLatencyMs = 0
			ep.LastSuccess = time.Time{}
			ep.CooldownUntil = time.Time{}
			break
		}
	}
	for i := range st.Chain.RPC {
		if st.Chain.RPC[i].URL == oldU {
			st.Chain.RPC[i].URL = newU
		}
	}
	return map[string]any{
		"ok":           true,
		"chain_id":     chainID,
		"chain_name":   st.Chain.Name,
		"old_url":      oldU,
		"new_url":      newU,
		"verified":     verify,
		"custom_count": len(s.custom[chainID]),
	}, nil
}

func (s *ChainStore) ListCustomEndpoints(filterChainID int) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cids []int
	for cid := range s.custom {
		if filterChainID > 0 && cid != filterChainID {
			continue
		}
		cids = append(cids, cid)
	}
	sort.Ints(cids)
	out := make([]map[string]any, 0)
	now := time.Now()
	for _, cid := range cids {
		st := s.chains[cid]
		chainName := ""
		chainSource := "custom"
		if st != nil {
			chainName = st.Chain.Name
			if st.Custom {
				chainSource = "custom"
			} else {
				chainSource = "chainlist"
			}
		}
		for _, ce := range s.custom[cid] {
			item := map[string]any{
				"chain_id":     cid,
				"chain_name":   chainName,
				"chain_source": chainSource,
				"url":          ce.URL,
				"tracking":     ce.Tracking,
				"added_at":     ce.AddedAt,
				"updated_at":   ce.UpdatedAt,
				"source_file":  s.customPath,
			}
			if st != nil {
				for _, ep := range st.Endpoints {
					if ep.URL != ce.URL {
						continue
					}
					item["successes"] = ep.Successes
					item["failures"] = ep.Failures
					item["consecutive_errors"] = ep.ConsecutiveErr
					item["last_error"] = ep.LastError
					item["last_latency_ms"] = ep.LastLatencyMs
					item["last_success"] = ep.LastSuccess
					item["cooldown_until"] = ep.CooldownUntil
					item["cooling_down"] = now.Before(ep.CooldownUntil)
					break
				}
			}
			out = append(out, item)
		}
	}
	return out
}
