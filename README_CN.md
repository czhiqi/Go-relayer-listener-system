# ERC-20 Relayer + Listener 系统（Go + Solidity）

生产级三路径充值架构。
Relayer 通过原生 EIP-2612 permit 或 Uniswap Permit2 处理免 Gas 充值（支持**任意** ERC-20 代币，包括 USDT）。
Listener 作为兜底层、审计层和直接转账检测器，具备自动确认功能。

---

## 系统架构

```
╔══════════════════════════════════════════════════════════════════╗
║                          用户（浏览器）                            ║
╠══════════════════════════════════════════════════════════════════╣
║  路径 A1（原生 Permit）  │  路径 A2（Permit2）  │  路径 B          ║
║  EIP-2612 代币           │  任意 ERC-20 (USDT)  │  直接转账         ║
║  signTypedData — 免 Gas  │  signTypedData       │  transfer()      ║
║         │                │  — 免 Gas             │  用户付 Gas       ║
╚═════════╪════════════════╪═══════════════════════╪═══════════════╝
          │                │                       │
          ▼                ▼                       ▼
┌──────────────────────────────────────────────────────────────────┐
│                         Go 后端                                   │
│                                                                   │
│  ┌───────────────────────┐    ┌──────────────────────────────┐   │
│  │    Relayer 服务        │    │      Listener 服务            │   │
│  │                        │    │                               │   │
│  │  • 接收 permit 或      │    │  模式 1: WebSocket（推送）     │   │
│  │    Permit2 签名        │    │  → SubscribeFilterLogs()      │   │
│  │  • 签名交易            │    │                               │   │
│  │  • 广播上链            │    │  模式 2: HTTP 轮询（兜底）     │   │
│  │  • 轮询 receipt        │    │  → FilterLogs() 逐区块扫描    │   │
│  │                        │    │                               │   │
│  │  source=relayer        │    │  监听：                       │   │
│  │  source=relayer-permit2│    │  • Deposited(source=*)        │   │
│  └──────┬─────────────────┘    │  • Transfer(to=合约地址)       │   │
│         │                      │                               │   │
│         │                      │  区块确认数检查               │   │
│         │                      │  (RequiredConfirms / 重组检测) │   │
│         │                      └──────────────┬───────────────┘   │
│         │                                     │                   │
│         └────────────┬────────────────────────┘                   │
│                      ▼                                            │
│            ┌──────────────────┐                                   │
│            │  PostgreSQL      │                                   │
│            │  deposits 表     │  ← upsert（幂等写入）            │
│            │  cursor 表       │  ← Listener 扫描进度             │
│            └──────────────────┘                                   │
│                                                                   │
│  REST API (Gin) — 通过 X-API-Key 认证：                           │
│    POST /api/v1/deposits          ← Relayer 提交（A1 或 A2）     │
│    GET  /api/v1/deposits/:id      ← 查询状态                    │
│    GET  /api/v1/deposits?user=0x  ← 列表查询（分页）             │
│    GET  /api/v1/health            ← 无需认证                    │
└──────────────────────────────────────────────────────────────────┘
          │                       │
          ▼                       ▼
┌──────────────────────────────────────────────────────────────────┐
│                      Ethereum（任意 EVM 链）                      │
│                                                                   │
│  DepositRelayer.sol                                               │
│  ┌──────────────────────────────────────────────────────────┐    │
│  │  depositWithPermit(...)    ← 路径 A1 (EIP-2612)         │    │
│  │    permit() + transferFrom() 合并为一笔交易              │    │
│  │    emit Deposited(source="relayer")                      │    │
│  │                                                          │    │
│  │  depositWithPermit2(...)   ← 路径 A2 (Uniswap Permit2)  │    │
│  │    Permit2.permitTransferFrom() 一笔交易完成              │    │
│  │    emit Deposited(source="relayer-permit2")              │    │
│  │    支持 USDT、WBTC 及任意 ERC-20                          │    │
│  │                                                          │    │
│  │  路径 B — 无需链上函数调用                                │    │
│  │    用户直接调用 token.transfer(合约地址, 金额)             │    │
│  │    Listener 检测 Transfer 事件并自动确认                   │    │
│  └──────────────────────────────────────────────────────────┘    │
│                                                                   │
│  Permit2（标准地址: 0x000000000022D473030F116dDEE9F6B43aC78BA3） │
│  PermitToken.sol（ERC-20 + EIP-2612 Permit — 测试用）            │
└──────────────────────────────────────────────────────────────────┘
```

---

## 充值路径说明

### 路径 A1 — 原生 Permit（EIP-2612 代币：DAI、USDC 等）

用户在链下签署 EIP-2612 permit → 前端 POST 到后端 → Relayer 提交 `depositWithPermit()` 上链 → 用户零 Gas 消耗。

### 路径 A2 — Permit2（任意 ERC-20，包括 USDT、WBTC）

一次性设置：用户对 Permit2 合约授权该代币。
之后每次充值：用户在链下签署 Permit2 `SignatureTransfer` 消息 → 前端 POST 到后端 → Relayer 提交 `depositWithPermit2()` 上链 → 用户零 Gas 消耗（一次性授权之后）。

### 路径 B — 直接转账（Listener 自动确认）

用户调用 `token.transfer(合约地址, 金额)` 并支付 Gas。Listener 检测到 `Transfer` 事件后，等待所需的区块确认数（如 6 个区块）后自动确认入账。无需链上通知函数。

---

## 事件流程

### 路径 A1/A2（Relayer 充值）

```
区块 N:
  DepositRelayer → emit Deposited(token, user, amount, id, source="relayer"|"relayer-permit2")
  Token 合约    → emit Transfer(from=用户, to=合约, value=金额)

Listener:
  handleDepositedEvent()
    → 通过 depositId 匹配 DB 记录（UUID ↔ bytes32 转换）
    → 检查 RequiredConfirms 区块深度
    → 升级状态：submitted → pending_confirm → confirmed
    → 与 Relayer 自身的 receipt 轮询通过原子 ConfirmDeposit 去重

  handleTransferEvent()
    → 检测到 Transfer 属于 Relayer 交易 → 跳过（不创建重复记录）
```

### 路径 B（直接转账）

```
区块 N:
  Token 合约 → emit Transfer(from=用户, to=合约, value=金额)

Listener:
  handleTransferEvent()
    → 创建 DB 记录（status=pending_confirm 或 confirmed，source=direct）
    → RequiredConfirms 个区块后自动确认 — 无需管理员操作
```

---

## 项目结构

```
relayer-listener-system/
├── contracts/
│   ├── PermitToken.sol            ERC-20 + EIP-2612 permit（测试代币）
│   └── DepositRelayer.sol         路径 A1 + A2 + 路径 B 链上合约
├── internal/
│   ├── config/config.go           基于环境变量的配置（解析失败即退出）
│   ├── store/store.go             PostgreSQL：充值记录 + Listener 游标
│   ├── contracts/abi.go           DepositRelayer + ERC-20 Transfer 的 ABI
│   ├── relayer/
│   │   ├── nonce.go               并发安全的 nonce 管理器
│   │   └── service.go             原生 permit + Permit2 交易构建器
│   ├── listener/
│   │   └── service.go             WS 订阅 + HTTP 轮询 + 重组保护
│   └── api/handler.go             Gin REST API（认证、校验、分页）
├── cmd/server/main.go             启动 Relayer + Listener + HTTP 服务器
├── sdk/deposit.ts                 前端 SDK（ethers v6）
├── go.mod
└── .env.example
```

---

## 快速开始

### 1. 部署合约

```bash
cd deploy-contracts
npm install
npx hardhat compile

# 编辑 .env 填入部署者私钥
npx hardhat run scripts/deploy.js --network sepolia
```

部署脚本会输出两个合约地址，将它们复制到后端 `.env` 中。

### 2. 配置

```bash
cp .env.example .env
# 填写：ETH_RPC_URL、ETH_WS_URL、RELAYER_PRIVATE_KEY、
#       RELAYER_CONTRACT_ADDRESS、TOKEN_ADDRESS、DB_DSN
```

### 3. 设置 PostgreSQL

```bash
createdb relayer_db
# 或通过 Docker：
docker run -d --name relayer-pg -e POSTGRES_USER=relayer \
  -e POSTGRES_PASSWORD=changeme -e POSTGRES_DB=relayer_db \
  -p 5432:5432 postgres:16
```

### 4. 运行

```bash
go mod tidy
go run ./cmd/server
```

进程启动两个 goroutine：
- **Relayer** — 等待 API 请求，提交 permit/Permit2 交易
- **Listener** — 持续监听链上事件，N 个区块确认后自动入账

---

## REST API

除 `/health` 外，所有接口需要 `X-API-Key` 请求头。

### `POST /api/v1/deposits`

提交签名的 permit，支持两种格式：

**原生 Permit（路径 A1）：**
```json
{
  "type":          "native",
  "user_address":  "0x用户地址",
  "token_address": "0x代币地址",
  "amount":        "1000000000000000000",
  "deadline":      1712345678,
  "v": 27,
  "r": "0x...",
  "s": "0x..."
}
```

**Permit2（路径 A2 — USDT 及任意 ERC-20）：**
```json
{
  "type":          "permit2",
  "user_address":  "0x用户地址",
  "token_address": "0xUSDT地址",
  "amount":        "1000000",
  "deadline":      1712345678,
  "nonce":         "0",
  "signature":     "0x..."
}
```

响应 `202`：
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

分页查询。可按 `source=relayer|relayer-permit2|direct` 过滤。返回：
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
无需认证。

---

## 充值状态生命周期

```
Relayer 路径：  pending → submitted → pending_confirm → confirmed
                                                     ↘ failed

直接转账路径：  （检测到 Transfer）→ pending_confirm → confirmed
                                  ↘ failed（链重组）
```

---

## Listener：WebSocket 与 HTTP 轮询对比

| | WebSocket | HTTP 轮询 |
|---|---|---|
| 延迟 | ~0ms（推送） | 1 个区块（~12s） |
| 节点支持 | Infura WS、Alchemy WS | 任意 HTTP RPC |
| 重连 | 自动回退到轮询 | 始终可用 |
| 游标持久化 | 每事件 | 每批次 |

当 WS URL 缺失或断开连接时，系统**自动回退**到 HTTP 轮询模式。

---

## 安全措施

| 风险 | 防护措施 |
|---|---|
| 重放攻击（相同 depositId） | 链上 `processedDeposits[bytes32]` 映射防重放 |
| 数据库重复写入 | `UpsertDeposit()` 使用 `ON CONFLICT DO UPDATE` |
| Listener 漏块 | `ListenerCursor` — 在 WS 和 HTTP 模式下均持久化 |
| Relayer 与 Listener 竞态 | 原子 `ConfirmDeposit()` 使用条件 WHERE 子句 |
| 区块重组（reorg） | `RequiredConfirms` — 等待 N 个区块确认；检测重组 |
| 抢跑 depositId | `onlyRelayer` 修饰符限制 `depositWithPermit` 调用方 |
| 代币跑路（rug pull） | 合约内白名单机制 |
| 非标准代币（USDT） | 所有转账使用 `SafeERC20`；免 Gas 路径使用 Permit2 |
| SendTransaction 超时 | txHash 在广播前计算；即使出错也会持久化 |
| depositId 不匹配 | 左对齐 UUID↔bytes32；Listener 优先通过 depositId 匹配 |
| API 滥用 / Gas 消耗攻击 | 所有写操作接口需 `X-API-Key` 认证 |
| 错误信息泄露 | 客户端收到通用错误消息；详细信息在服务端日志记录 |
| 输入校验 | 地址格式、金额范围、v/r/s 格式在中继前校验 |

---

## 生产就绪清单

- [x] `depositWithPermit` / `depositWithPermit2` 的 `onlyRelayer` 访问控制
- [x] `SafeERC20` 兼容非标准代币
- [x] 原子 `ConfirmDeposit` 防止 Relayer/Listener 竞态条件
- [x] `RequiredConfirms` 区块深度检查 + 重组检测
- [x] Listener 游标在 WebSocket 和 HTTP 模式下均持久化
- [x] API 输入校验（地址格式、金额、v/r/s、deadline）
- [x] API 认证（`X-API-Key`）
- [x] 错误消息脱敏（不向客户端暴露内部细节）
- [x] 分页列表查询
- [x] 优雅关闭 + Listener panic 恢复
- [x] PostgreSQL 替代 SQLite
- [x] Permit2 支持 USDT 及非 EIP-2612 代币
- [x] 直接转账自动确认（无需管理员手动操作）
- [ ] 使用 KMS/HSM 管理 `RELAYER_PRIVATE_KEY`
- [ ] 添加按 `user_address` 的速率限制
- [ ] 添加 Prometheus `/metrics` 监控端点
- [ ] Relayer 钱包 ETH 余额低于阈值时告警
- [ ] 将 `LISTENER_START_BLOCK` 设置为合约部署区块号
