---
name: chaincheck
description: Multi-chain EVM JSON-RPC access and RPC endpoint management through the chaincheck MCP server and its local Foundry gateway. Use when querying EVM chains, balances, bytecode, storage, or contracts; calling arbitrary JSON-RPC methods; checking/fixing RPC health and failover; managing custom endpoints outside rpcs.json; or configuring Foundry cast/forge/anvil to use chaincheck as a resilient RPC URL.
---

# chaincheck

chaincheck is a zero-dependency Go MCP (stdio) server plus an optional local HTTP JSON-RPC gateway for multi-chain EVM access.

- Base chain data comes from Chainlist (`rpcs.json`, cached in `chains_cache.json`).
- Extra endpoints are managed separately in `custom_endpoints.json` (`CHAINCHECK_CUSTOM_RPCS`), never in `rpcs.json`.
- Both MCP calls and the gateway use endpoint rotation, retry, per-endpoint cooldown, and health tracking.
- All endpoints are configured for HTTP(S) JSON-RPC; WebSocket URLs are rejected.

## Prerequisites

- The `chaincheck` MCP server must be registered in the host (for OpenCode: `~/.config/opencode/opencode.json` under `mcp.servers.chaincheck`).
- If tools are unavailable, tell the user the MCP server is not installed/registered; do not guess chain data.
- For Foundry usage, the `chaincheck-mcp` binary must be built and runnable.

## MCP tools

Use these tools instead of raw curl when the MCP server is available:

- `list_chains` — search 3,160+ EVM chains (`query`, `include_testnets`, `limit`). Use first to resolve a `chain_id`.
- `get_chain` — chain metadata, explorers, all endpoints, health/cooldown state, custom flags (`custom`, `custom_chain`).
- `check_chain` — probe endpoints with `eth_chainId` + `eth_blockNumber`, verify chain id, update health.
- `reconnect_chain` — reset failures/cooldowns and re-probe endpoints.
- `rpc_call` — any JSON-RPC method on a chain (`chain_id`, `method`, `params`, optional `timeout_ms`, `max_attempts`).
- `call_contract` — `eth_call` using raw `data`, or Solidity `method` + `args`; optional `outputs` ABI types decode the result.
- `get_balance` — native balance in wei, hex, and formatted units.
- `get_code` — bytecode, contract detection, size, EIP-7702 delegation target.
- `get_storage_at` — read a storage slot (hex or decimal slot).
- `add_rpc_endpoint` — add one or more custom HTTP(S) endpoints (`url` or `urls`, default `verify: true`).
- `list_custom_rpc_endpoints` — list extras with source file and health (`chain_id` optional).
- `update_rpc_endpoint` — replace a custom endpoint URL (`url`, `new_url`, default `verify: true`).
- `remove_rpc_endpoint` — remove a custom endpoint; built-in Chainlist endpoints cannot be removed.

## Standard workflow

1. Resolve chain id:
   - `list_chains` with `query` (e.g. `"base"`, `"ethereum"`, `"56"`).
2. Inspect endpoint health when a chain is new or calls fail:
   - `get_chain` for `endpoint_health` and per-endpoint details.
   - `check_chain` if health is unknown; `reconnect_chain` to reset cooldown/failure state.
3. Read data:
   - Prefer dedicated tools: `get_balance`, `get_code`, `get_storage_at`, `call_contract`.
   - Use `rpc_call` for everything else (`eth_blockNumber`, `eth_getLogs`, `eth_getTransactionByHash`, `eth_feeHistory`, etc.).
4. For contract calls, pass ABI signature and args when possible:
   - `method: "balanceOf(address)"`, `args: ["0x..."]`, `outputs: ["uint256"]`.
5. On an RPC failure, inspect the returned `attempt_log`; check chain health before retrying blindly.

## Managing extra RPC endpoints

Use custom endpoints for private/paid provider URLs, rate-limit issues, or a chain missing from Chainlist.

Add one or more endpoints (verification default true):

```json
{
  "chain_id": 1,
  "urls": ["https://my-private-rpc.example/key"],
  "verify": true
}
```

For a chain not in Chainlist, provide metadata so a synthetic chain entry is persisted:

```json
{
  "chain_id": 424242,
  "url": "https://rpc.my-chain.example",
  "chain_name": "My Custom Chain",
  "native_symbol": "MYC",
  "native_decimals": 18,
  "is_testnet": false,
  "verify": true
}
```

Rules and safeguards:

- Never edit `rpcs.json` to add extras; use the custom endpoint tools or `custom_endpoints.json`.
- `verify: true` probes `eth_chainId` (must match `chain_id`) and `eth_blockNumber`; reject mismatched/unreachable URLs.
- Use `verify: false` only when deliberately adding an unverified URL.
- Use `list_custom_rpc_endpoints` to audit extras and `update_rpc_endpoint` / `remove_rpc_endpoint` to maintain them.
- If the extras file is edited manually, call `refresh_chains` to reload it (it also preserves tools-managed extras).
- Custom endpoint URLs may contain API keys; do not print the file contents unnecessarily or commit `custom_endpoints.json`.

## Foundry integration (seamless mode)

Foundry does not consume MCP directly. Use the built-in HTTP gateway so Foundry gets chaincheck rotation/failover and custom endpoints.

Start the gateway (one terminal or background process):

```sh
./chaincheck-mcp serve -addr 127.0.0.1:8545
# or: CHAINCHECK_HTTP_ADDR=127.0.0.1:8545 ./chaincheck-mcp serve
```

Endpoint format:

```text
POST http://127.0.0.1:8545/<chain_id>
POST http://127.0.0.1:8545/rpc/<chain_id>
GET  http://127.0.0.1:8545/healthz
```

Examples:

```sh
# Ethereum mainnet through the gateway
export ETH_RPC_URL=http://127.0.0.1:8545/1
cast block-number
cast balance 0x00000000219ab540356cBB839Cbe05303d7705Fa --rpc-url "$ETH_RPC_URL"
```

Foundry config (`foundry.toml`):

```toml
[rpc_endpoints]
mainnet = "http://127.0.0.1:8545/1"
sepolia = "http://127.0.0.1:8545/11155111"
base = "http://127.0.0.1:8545/8453"
mycustom = "http://127.0.0.1:8545/424242"
```

```sh
forge test --fork-url mainnet
anvil --fork-url mainnet
forge script script/Deploy.s.sol --rpc-url mainnet
```

Important:

- Bind the gateway to `127.0.0.1` unless intentionally exposing it; it has no auth.
- Confirm the gateway is running with `curl -s http://127.0.0.1:8545/healthz`.
- Custom endpoints added/updated/removed via MCP are automatically used by the gateway.
- The gateway forwards arbitrary JSON-RPC and supports batches, preserving JSON-RPC/revert errors.
- Never paste private keys into MCP tool arguments; signed transactions belong to Foundry/wallet tooling.

## Troubleshooting

- `chain ... not found` — resolve with `list_chains`; if absent from Chainlist, add a custom endpoint with chain metadata.
- `all RPC attempt(s) failed` — inspect `attempt_log`, then run `check_chain` or add/update a custom endpoint.
- `chain id mismatch` — the URL points at the wrong network; do not add it without correcting the URL/chain id.
- Foundry connection refused — start `chaincheck-mcp serve` and verify `/healthz`.
- Foundry works but custom endpoint not used — ensure gateway process uses the same `CHAINCHECK_CUSTOM_RPCS` path; call `refresh_chains` after manual file edits or restart the gateway.
