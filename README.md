# chaincheck

Go MCP (stdio) worker for multi-chain EVM JSON-RPC access.

- Chain database: `https://chainlist.org/rpcs.json` (3,160+ EVM chains), cached in `chains_cache.json` (24h TTL, `refresh_chains` forces refresh).
- Automatic RPC endpoint rotation, retry, per-endpoint cooldown and auto-reconnect when cooldowns expire.
- Health checks (`check_chain`) probe `eth_chainId` (must match chain id) + `eth_blockNumber`.
- `reconnect_chain` resets failure/cooldown state and re-probes endpoints.
- Minimal ABI encoder/decoder (static types, bytes/string) with Keccak-256 implemented in-tree; zero external Go dependencies.

## Build

```sh
cd /path/to/chaincheck
go build -o chaincheck-mcp .
```

## Run (stdio MCP)

```sh
./chaincheck-mcp
```

Env:
- `CHAINCHECK_CACHE` — cache path (default `chains_cache.json` in cwd)
- `CHAINCHECK_TIMEOUT_SECONDS` — per-RPC attempt timeout (default 15)

## Tools

| Tool | Purpose |
|---|---|
| `list_chains` | Search chains (query, include_testnets, limit) |
| `get_chain` | Chain details + RPC endpoints and health state |
| `refresh_chains` | Force re-fetch `https://chainlist.org/rpcs.json` |
| `check_chain` | Probe endpoints, verify chain id, update health |
| `reconnect_chain` | Reset failed/cooldown endpoints and re-probe |
| `rpc_call` | Any JSON-RPC method with rotation/retry |
| `call_contract` | `eth_call` with raw data or ABI method+args+outputs |
| `get_balance` | Native balance (wei + formatted) |
| `get_code` | Bytecode, size, EIP-7702 delegation target |
| `get_storage_at` | Read storage slot |

## OpenCode config

Registered globally under `mcp.servers.chaincheck` in `~/.config/opencode/opencode.json`.
