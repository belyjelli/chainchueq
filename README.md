# chaincheck

Go MCP (stdio) worker + local HTTP JSON-RPC gateway for multi-chain EVM JSON-RPC access.

- Chain database: `https://chainlist.org/rpcs.json` (3,160+ EVM chains), cached in `chains_cache.json` (24h TTL, `refresh_chains` forces refresh).
- Automatic RPC endpoint rotation, retry, per-endpoint cooldown and auto-reconnect when cooldowns expire.
- Health checks (`check_chain`) probe `eth_chainId` (must match chain id) + `eth_blockNumber`.
- `reconnect_chain` resets failure/cooldown state and re-probes endpoints.
- Custom/extra endpoints managed separately from `rpcs.json` with persistent add/list/update/remove tools.
- Optional HTTP gateway (`serve` mode) so Foundry `cast`/`forge`/`anvil` can use one resilient chaincheck URL.
- Minimal ABI encoder/decoder (static types, bytes/string) with Keccak-256 implemented in-tree; zero external Go dependencies.

## Build

```sh
cd /path/to/chaincheck   # or your clone path
go build -o chaincheck-mcp .
# or: make build
```

## Run (stdio MCP)

```sh
./chaincheck-mcp
```

## Run (HTTP JSON-RPC gateway)

```sh
./chaincheck-mcp serve -addr 127.0.0.1:8545
# or set CHAINCHECK_HTTP_ADDR=127.0.0.1:8545 and run: ./chaincheck-mcp serve
```

Gateway routes:

```text
POST http://127.0.0.1:8545/<chain_id>       # e.g. /1, /56, /8453, /424242
POST http://127.0.0.1:8545/rpc/<chain_id>   # same, explicit /rpc prefix
GET  http://127.0.0.1:8545/healthz          # liveness check
```

Requests are forwarded through chaincheck's endpoint rotation/retry/cooldown and use both Chainlist endpoints and custom endpoints. JSON-RPC batches and revert/application errors are preserved.

Env:
- `CHAINCHECK_CACHE` — cache path (default `chains_cache.json` in cwd)
- `CHAINCHECK_CUSTOM_RPCS` — custom endpoints file (default `custom_endpoints.json` next to the cache)
- `CHAINCHECK_TIMEOUT_SECONDS` — per-RPC attempt timeout (default 15)
- `CHAINCHECK_HTTP_ADDR` — default gateway bind address for `serve` (default `127.0.0.1:8545`)

## Tools

| Tool | Purpose |
|---|---|
| `list_chains` | Search chains (query, include_testnets, limit) |
| `get_chain` | Chain details + RPC endpoints and health state |
| `refresh_chains` | Force re-fetch `https://chainlist.org/rpcs.json` and reload custom endpoints file |
| `check_chain` | Probe endpoints, verify chain id, update health |
| `reconnect_chain` | Reset failed/cooldown endpoints and re-probe |
| `add_rpc_endpoint` | Add custom HTTP(S) RPC endpoint(s) to a chain (including chains not in Chainlist); verifies and persists |
| `list_custom_rpc_endpoints` | List custom endpoints outside `rpcs.json` with health state (optional chain_id filter) |
| `update_rpc_endpoint` | Replace a custom endpoint URL (optional probe, resets health, persists) |
| `remove_rpc_endpoint` | Remove a custom endpoint (built-in Chainlist endpoints cannot be removed) |
| `rpc_call` | Any JSON-RPC method with rotation/retry |
| `call_contract` | `eth_call` with raw data or ABI method+args+outputs |
| `get_balance` | Native balance (wei + formatted) |
| `get_code` | Bytecode, size, EIP-7702 delegation target |
| `get_storage_at` | Read storage slot |

## Custom RPC endpoints (separate from `rpcs.json`)

Extra endpoints are managed in their own file (`custom_endpoints.json`, override with
`CHAINCHECK_CUSTOM_RPCS`) and are never written into `rpcs.json` or `chains_cache.json`.
`rpcs.json` / Chainlist remains the built-in source; `refresh_chains` reloads the extras
file too, so manual edits are picked up without regenerating Chainlist data.

Add endpoints:

```json
{
  "chain_id": 1,
  "url": "https://my-private-rpc.example/key",
  "verify": true
}
```

For a chain not in Chainlist, provide metadata; a synthetic chain entry is created and persisted:

```json
{
  "chain_id": 424242,
  "url": "https://rpc.my-custom-chain.example",
  "chain_name": "My Custom Chain",
  "native_symbol": "MYC",
  "native_decimals": 18,
  "is_testnet": false,
  "verify": true
}
```

Management tools:
- `list_custom_rpc_endpoints` — list all custom endpoints (or `{ "chain_id": 1 }`) with health/cooldown and the extras file path.
- `update_rpc_endpoint` — `{ "chain_id": 1, "url": "old", "new_url": "new", "verify": true }`; replaces URL, resets health, persists atomically.
- `remove_rpc_endpoint` — removes a custom endpoint; removing the last endpoint of a custom-only chain also removes the synthetic chain.
- `get_chain` marks custom endpoints with `custom: true` and custom-only chains with `custom_chain: true`.

Other details:
- `url` or `urls` accepts one or more `http://` / `https://` endpoints (WebSocket URLs are rejected).
- With `verify: true` (default), each URL is probed with `eth_chainId` (must match `chain_id`) and `eth_blockNumber`; failed or chain-id-mismatched endpoints are not added, and per-URL results include the probe details.
- With `verify: false`, URLs are added directly without probing.
- Duplicate URLs and endpoints already present from Chainlist are rejected.
- Custom endpoints participate in normal rotation/retry/health tracking.
- The extras file schema is versioned (`version: 2`), with `chains` (custom-only chain metadata) and `endpoints` arrays; writes use atomic temp-file replace.

## Foundry integration

Foundry (`cast`, `forge`, `anvil`) expects an HTTP JSON-RPC URL and cannot call MCP directly. Start the gateway and point Foundry at `http://127.0.0.1:8545/<chain_id>`:

```sh
./chaincheck-mcp serve -addr 127.0.0.1:8545
curl -s http://127.0.0.1:8545/healthz
```

### `foundry.toml` named endpoints

```toml
[rpc_endpoints]
mainnet = "http://127.0.0.1:8545/1"
sepolia = "http://127.0.0.1:8545/11155111"
base = "http://127.0.0.1:8545/8453"
mycustom = "http://127.0.0.1:8545/424242"
```

### Environment variable

```sh
export ETH_RPC_URL=http://127.0.0.1:8545/1
cast block-number
cast balance 0x00000000219ab540356cBB839Cbe05303d7705Fa
cast call 0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48 "totalSupply()(uint256)"
```

### Commands

```sh
cast block-number --rpc-url http://127.0.0.1:8545/1
forge test --fork-url mainnet
forge script script/Deploy.s.sol --rpc-url mainnet
anvil --fork-url mainnet
```

Notes:
- The gateway uses the same store as MCP, so custom endpoints added via `add_rpc_endpoint` are automatically used by Foundry.
- Bind to `127.0.0.1` by default; the gateway has no authentication.
- Gateway JSON-RPC requests preserve IDs, batch arrays, and application/revert errors.
- If using a custom scope for MCP, make sure the gateway process uses the same `CHAINCHECK_CUSTOM_RPCS` path.

## OpenCode skill

The repo ships an installable skill at `skills/chaincheck/SKILL.md` so agents know when/how to use chaincheck, custom endpoint management, and the Foundry gateway.

### Install the skill

```sh
# from the repo root
make install-skill
# equivalent to:
mkdir -p ~/.config/opencode/skills
rm -rf ~/.config/opencode/skills/chaincheck
cp -R skills/chaincheck ~/.config/opencode/skills/chaincheck
```

Restart OpenCode after installing. The skill is discovered from `~/.config/opencode/skills/chaincheck/SKILL.md`.

### Prerequisite: MCP server registration

The skill only provides instructions; the MCP server must also be registered in `~/.config/opencode/opencode.json`:

```json
{
  "mcp": {
    "servers": {
      "chaincheck": {
        "type": "local",
        "command": ["/path/to/chaincheck/chaincheck-mcp"],
        "cwd": "/path/to/chaincheck",
        "pool": true,
        "protocol": "legacy"
      }
    }
  }
}
```

For other MCP hosts, register `./chaincheck-mcp` as a stdio MCP server with the same command and `CHAINCHECK_*` env vars as needed.

## OpenCode config

Registered globally under `mcp.servers.chaincheck` in `~/.config/opencode/opencode.json`.
