# ERC-20 Relayer + Listener System (Go + Solidity)

Production-grade triple-path deposit architecture.
Relayer handles gasless deposits via native EIP-2612 permit or Uniswap Permit2 (supports **any** ERC-20 including USDT).
Listener acts as fallback, audit layer, and direct-transfer detector with auto-confirmation.

---

## Architecture

```
╔══════════════════════════════════════════════════════════════════╗
║                         USER (Browser)                           ║
╠══════════════════════════════════════════════════════════════════╣
║  PATH A1 (Native Permit)  │  PATH A2 (Permit2)  │  PATH B       ║
║  EIP-2612 tokens          │  ANY ERC-20 (USDT)   │  Direct       ║
║  signTypedData — no gas   │  signTypedData       │  transfer()   ║
║         │                 │  — no gas             │  user pays    ║
╚═════════╪═════════════════╪═══════════════════════╪══════════════╝
          │                 │                       │
          ▼                 ▼                       ▼
┌──────────────────────────────────────────────────────────────────┐
│                         Go Backend                                │
│                                                                   │
│  ┌───────────────────────┐    ┌──────────────────────────────┐   │
│  │    Relayer Service     │    │      Listener Service         │   │
│  │                        │    │                               │   │
│  │  • Receives permit or  │    │  Mode 1: WebSocket (push)     │   │
│  │    Permit2 signature   │    │  → SubscribeFilterLogs()      │   │
│  │  • Signs tx            │    │                               │   │
│  │  • Broadcasts          │    │  Mode 2: HTTP Poll fallback   │   │
│  │  • Polls receipt       │    │  → FilterLogs() per block     │   │
│  │                        │    │                               │   │
│  │  source=relayer        │    │  Watches:                     │   │
│  │  source=relayer-permit2│    │  • Deposited(source=*)        │   │
│  └──────┬─────────────────┘    │  • Transfer(to=contract)      │   │
│         │                      │                               │   │
│         │                      │  Block confirmation check     │   │
│         │                      │  (RequiredConfirms / reorg)   │   │
│         │                      └──────────────┬───────────────┘   │
│         │                                     │                   │
│         └────────────┬────────────────────────┘                   │
│                      ▼                                            │
│            ┌──────────────────┐                                   │
│            │  PostgreSQL      │                                   │
│            │  deposits table  │  ← upsert (idempotent)           │
│            │  cursor  table   │  ← listener resume point         │
│            └──────────────────┘                                   │
│                                                                   │
│  REST API (Gin) — authenticated via X-API-Key:                    │
│    POST /api/v1/deposits          ← Relayer submit (A1 or A2)    │
│    GET  /api/v1/deposits/:id      ← poll status                  │
│    GET  /api/v1/deposits?user=0x  ← list (paginated)             │
│    GET  /api/v1/health            ← unauthenticated              │
└──────────────────────────────────────────────────────────────────┘
          │                       │
          ▼                       ▼
┌──────────────────────────────────────────────────────────────────┐
│                      Ethereum (Any EVM chain)                     │
│                                                                   │
│  DepositRelayer.sol                                               │
│  ┌──────────────────────────────────────────────────────────┐    │
│  │  depositWithPermit(...)    ← PATH A1 (EIP-2612)         │    │
│  │    permit() + transferFrom() in one tx                   │    │
│  │    emit Deposited(source="relayer")                      │    │
│  │                                                          │    │
│  │  depositWithPermit2(...)   ← PATH A2 (Uniswap Permit2)  │    │
│  │    Permit2.permitTransferFrom() in one tx                │    │
│  │    emit Deposited(source="relayer-permit2")              │    │
│  │    Works with USDT, WBTC, any ERC-20                     │    │
│  │                                                          │    │
│  │  PATH B — no on-chain function needed                    │    │
│  │    user calls token.transfer(contract, amount)           │    │
│  │    Listener detects Transfer event + auto-confirms       │    │
│  └──────────────────────────────────────────────────────────┘    │
│                                                                   │
│  Permit2 (canonical: 0x000000000022D473030F116dDEE9F6B43aC78BA3) │
│  PermitToken.sol (ERC-20 + EIP-2612 Permit — for testing)        │
└──────────────────────────────────────────────────────────────────┘
```

---

## Deposit Paths

### PATH A1 — Native Permit (EIP-2612 tokens: DAI, USDC, etc.)

User signs an EIP-2612 permit off-chain → frontend POSTs to backend → Relayer submits `depositWithPermit()` on-chain → user pays zero gas.

### PATH A2 — Permit2 (ANY ERC-20 including USDT, WBTC)

One-time setup: user approves the Permit2 contract for the token.
Then for each deposit: user signs a Permit2 `SignatureTransfer` message off-chain → frontend POSTs to backend → Relayer submits `depositWithPermit2()` on-chain → user pays zero gas (after the one-time approve).

### PATH B — Direct Transfer (Listener auto-confirms)

User sends `token.transfer(contractAddress, amount)` and pays gas. The Listener detects the `Transfer` event and auto-confirms the deposit after the required number of block confirmations (e.g., 6 blocks). No on-chain notify function needed.

---

## Event Flow

### PATH A1/A2 (Relayer deposit)

```
Block N:
  DepositRelayer → emit Deposited(token, user, amount, id, source="relayer"|"relayer-permit2")
  Token contract → emit Transfer(from=user, to=contract, value=amount)

Listener:
  handleDepositedEvent()
    → matches DB record via depositId (UUID ↔ bytes32 conversion)
    → checks RequiredConfirms block depth
    → upgrades status: submitted → pending_confirm → confirmed
    → (deduplicates with Relayer's own receipt poller via atomic ConfirmDeposit)

  handleTransferEvent()
    → detects Transfer belongs to a Relayer tx → skips (no duplicate record)
```

### PATH B (Direct transfer)

```
Block N:
  Token contract → emit Transfer(from=user, to=contract, value=amount)

Listener:
  handleTransferEvent()
    → creates DB record (status=pending_confirm or confirmed, source=direct)
    → auto-confirms after RequiredConfirms blocks — no admin action needed
```

---

## Project Structure

```
relayer-listener-system/
├── contracts/
│   ├── PermitToken.sol            ERC-20 + EIP-2612 permit (test token)
│   └── DepositRelayer.sol         PATH A1 + A2 + PATH B on-chain
├── internal/
│   ├── config/config.go           Env-based config (fail-fast on parse errors)
│   ├── store/store.go             PostgreSQL: deposits + listener cursor
│   ├── contracts/abi.go           ABI JSON for DepositRelayer + ERC-20 Transfer
│   ├── relayer/
│   │   ├── nonce.go               Concurrent-safe nonce manager
│   │   └── service.go             Native permit + Permit2 tx builder
│   ├── listener/
│   │   └── service.go             WS subscription + HTTP poll + reorg protection
│   └── api/handler.go             Gin REST API (authenticated, validated, paginated)
├── cmd/server/main.go             Boots Relayer + Listener + HTTP server
├── sdk/deposit.ts                 Frontend SDK (ethers v6)
├── go.mod
└── .env.example
```

---

## Quick Start

### 1. Deploy contracts

```bash
cd deploy-contracts
npm install
npx hardhat compile

# Edit .env with your deployer private key
npx hardhat run scripts/deploy.js --network sepolia
```

The deploy script outputs both contract addresses. Copy them to your backend `.env`.

### 2. Configure

```bash
cp .env.example .env
# Fill in: ETH_RPC_URL, ETH_WS_URL, RELAYER_PRIVATE_KEY,
#          RELAYER_CONTRACT_ADDRESS, TOKEN_ADDRESS, DB_DSN
```

### 3. Set up PostgreSQL

```bash
createdb relayer_db
# Or via Docker:
docker run -d --name relayer-pg -e POSTGRES_USER=relayer \
  -e POSTGRES_PASSWORD=changeme -e POSTGRES_DB=relayer_db \
  -p 5432:5432 postgres:16
```

### 4. Run

```bash
go mod tidy
go run ./cmd/server
```

The process starts two goroutines:
- **Relayer** — waits for API requests, submits permit/Permit2 txns
- **Listener** — watches chain events, auto-confirms deposits after N blocks

---

## REST API

All endpoints except `/health` require `X-API-Key` header.

### `POST /api/v1/deposits`

Submit a signed permit. Supports two formats:

**Native Permit (PATH A1):**
```json
{
  "type":          "native",
  "user_address":  "0xUser",
  "token_address": "0xToken",
  "amount":        "1000000000000000000",
  "deadline":      1712345678,
  "v": 27,
  "r": "0x...",
  "s": "0x..."
}
```

**Permit2 (PATH A2 — USDT, any ERC-20):**
```json
{
  "type":          "permit2",
  "user_address":  "0xUser",
  "token_address": "0xUSDT",
  "amount":        "1000000",
  "deadline":      1712345678,
  "nonce":         "0",
  "signature":     "0x..."
}
```

Response `202`:
```json
{
  "deposit_id": "uuid",
  "source":     "relayer",
  "status":     "submitted",
  "tx_hash":    "0x..."
}
```

### `GET /api/v1/deposits/:id`
```json
{
  "deposit_id":    "uuid",
  "source":        "relayer",
  "status":        "confirmed",
  "block_number":  19500000,
  "confirmed_at":  "2024-04-01T10:00:15Z"
}
```

### `GET /api/v1/deposits?user=0x...&source=direct&limit=50&offset=0`

Paginated. Filter by `source=relayer|relayer-permit2|direct`. Returns:
```json
{
  "deposits": [...],
  "count":    5,
  "total":    42,
  "limit":    50,
  "offset":   0
}
```

### `GET /api/v1/health`
Unauthenticated.

---

## Deposit Status Lifecycle

```
Relayer path:   pending → submitted → pending_confirm → confirmed
                                                     ↘ failed

Direct path:    (Transfer detected) → pending_confirm → confirmed
                                    ↘ failed (reorg)
```

---

## Listener: WebSocket vs HTTP Poll

| | WebSocket | HTTP Poll |
|---|---|---|
| Latency | ~0ms (push) | 1 block (~12s) |
| Node support | Infura WS, Alchemy WS | Any HTTP RPC |
| Reconnect | Auto-fallback to poll | Always available |
| Cursor persistence | Per-event | Per-batch |

The system **automatically falls back** to HTTP polling if the WS URL is missing or disconnects.

---

## Security Measures

| Risk | Mitigation |
|---|---|
| Replay (same depositId) | `processedDeposits[bytes32]` on-chain guard |
| Duplicate DB insert | `UpsertDeposit()` with `ON CONFLICT DO UPDATE` |
| Listener missing a block | `ListenerCursor` — persisted in both WS and HTTP modes |
| Relayer + Listener race | Atomic `ConfirmDeposit()` with conditional WHERE clause |
| Block reorg | `RequiredConfirms` — waits N blocks before confirming; detects reorgs |
| Front-running depositId | `onlyRelayer` modifier restricts `depositWithPermit` caller |
| Token rug | Whitelist enforced in contract |
| Non-standard tokens (USDT) | `SafeERC20` for all transfers; Permit2 for gasless path |
| SendTransaction timeout | txHash computed pre-broadcast; persisted even on error |
| DepositId mismatch | Left-aligned UUID↔bytes32; Listener matches by depositId first |
| API abuse / gas drain | `X-API-Key` authentication on all mutation endpoints |
| Error info leakage | Generic error messages to clients; details logged server-side |
| Input validation | Address format, amount range, v/r/s format checked before relay |

---

## Production Checklist

- [x] `onlyRelayer` access control on `depositWithPermit` / `depositWithPermit2`
- [x] `SafeERC20` for non-standard token compatibility
- [x] Atomic `ConfirmDeposit` to prevent Relayer/Listener race condition
- [x] `RequiredConfirms` block depth check with reorg detection
- [x] Listener cursor persistence in both WebSocket and HTTP modes
- [x] API input validation (address format, amount, v/r/s, deadline)
- [x] API authentication (`X-API-Key`)
- [x] Error message sanitization (no internal details to clients)
- [x] Paginated list queries
- [x] Graceful shutdown with Listener panic recovery
- [x] PostgreSQL instead of SQLite
- [x] Permit2 support for USDT and non-EIP-2612 tokens
- [x] Direct transfer auto-confirmation (no manual admin step)
- [ ] Use KMS/HSM for `RELAYER_PRIVATE_KEY`
- [ ] Add rate limiting per `user_address`
- [ ] Add Prometheus `/metrics` endpoint
- [ ] Alert when Relayer wallet ETH balance < threshold
- [ ] Set `LISTENER_START_BLOCK` to your deployment block
