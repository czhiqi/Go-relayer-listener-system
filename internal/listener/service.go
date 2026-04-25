package listener

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"go.uber.org/zap"

	"relayer-listener-system/internal/contracts"
	"relayer-listener-system/internal/relayer"
	"relayer-listener-system/internal/store"
)

// ─── Event signatures (keccak256 of event signature string) ──────────────────

const (
	// Deposited(address indexed token, address indexed user, uint256 amount, bytes32 indexed depositId, string source)
	topicDeposited = "0x5548c837ab068cf56a2c2479df0af0b17b4c9839e773e8e89e34f75dd69d8a7b"
	// Transfer(address indexed from, address indexed to, uint256 value)
	topicTransfer = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
)

// Config holds everything the Listener needs.
type Config struct {
	RPCURL           string
	WSRPCURL         string // optional — enables push-based subscriptions
	ContractAddr     string // DepositRelayer address
	TokenAddr        string // watched ERC-20 address
	StartBlock       uint64 // resume from this block if no cursor exists
	RequiredConfirms uint64 // blocks to wait before crediting (default 1)
	PollIntervalSec  int    // fallback HTTP poll interval
}

// Service listens for on-chain events and reconciles them with the store.
type Service struct {
	cfg          Config
	httpClient   *ethclient.Client
	wsClient     *ethclient.Client // nil if no WS URL configured
	relayerABI   abi.ABI
	transferABI  abi.ABI
	store        *store.Store
	log          *zap.Logger
	contractAddr common.Address
	tokenAddr    common.Address
}

func New(cfg Config, st *store.Store, log *zap.Logger) (*Service, error) {
	httpClient, err := ethclient.Dial(cfg.RPCURL)
	if err != nil {
		return nil, fmt.Errorf("listener http dial: %w", err)
	}

	var wsClient *ethclient.Client
	if cfg.WSRPCURL != "" {
		wsClient, err = ethclient.Dial(cfg.WSRPCURL)
		if err != nil {
			log.Warn("listener: WS dial failed, falling back to HTTP poll", zap.Error(err))
		}
	}

	relayerABI, err := abi.JSON(strings.NewReader(contracts.DepositRelayerABI))
	if err != nil {
		return nil, fmt.Errorf("parse relayer ABI: %w", err)
	}
	transferABI, err := abi.JSON(strings.NewReader(contracts.ERC20TransferABI))
	if err != nil {
		return nil, fmt.Errorf("parse transfer ABI: %w", err)
	}

	if cfg.RequiredConfirms == 0 {
		cfg.RequiredConfirms = 1
	}
	if cfg.PollIntervalSec == 0 {
		cfg.PollIntervalSec = 12
	}

	return &Service{
		cfg:          cfg,
		httpClient:   httpClient,
		wsClient:     wsClient,
		relayerABI:   relayerABI,
		transferABI:  transferABI,
		store:        st,
		log:          log,
		contractAddr: common.HexToAddress(cfg.ContractAddr),
		tokenAddr:    common.HexToAddress(cfg.TokenAddr),
	}, nil
}

// Run starts the listener. Blocks until ctx is cancelled.
// Tries WebSocket subscription first; falls back to HTTP block polling.
func (s *Service) Run(ctx context.Context) {
	if s.wsClient != nil {
		s.log.Info("listener: starting WebSocket mode")
		if err := s.runWebSocket(ctx); err != nil {
			s.log.Warn("listener: WebSocket failed, switching to poll mode", zap.Error(err))
		}
	}
	s.log.Info("listener: starting HTTP poll mode",
		zap.Int("pollSec", s.cfg.PollIntervalSec),
	)
	s.runPoll(ctx)
}

// ─── WebSocket Mode ───────────────────────────────────────────────────────────

func (s *Service) runWebSocket(ctx context.Context) error {
	// Fix S-06: Only subscribe to the DepositRelayer contract.
	// We no longer need to watch token Transfer events separately because
	// PATH B is handled purely by Deposited events (or, since notifyDeposit
	// is removed, by watching Transfer events to the contract address ONLY
	// from the contract's own events). See handleLog for the filtering logic.
	//
	// Actually, we still watch both addresses but filter properly in handleLog
	// to avoid S-06 (Relayer Transfer events being misclassified).
	query := ethereum.FilterQuery{
		Addresses: []common.Address{s.contractAddr, s.tokenAddr},
	}

	logCh := make(chan types.Log, 64)
	sub, err := s.wsClient.SubscribeFilterLogs(ctx, query, logCh)
	if err != nil {
		return fmt.Errorf("subscribe logs: %w", err)
	}
	defer sub.Unsubscribe()

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-sub.Err():
			return fmt.Errorf("subscription error: %w", err)
		case vLog := <-logCh:
			if handleErr := s.handleLog(ctx, vLog); handleErr != nil {
				s.log.Error("listener: event handling error (WS)", zap.Error(handleErr))
			}
			// Fix M-07: Persist cursor in WebSocket mode
			if err := s.store.SaveListenerCursor(vLog.BlockNumber); err != nil {
				s.log.Error("listener: save cursor (WS)", zap.Error(err))
			}
		}
	}
}

// ─── HTTP Poll Mode ───────────────────────────────────────────────────────────

func (s *Service) runPoll(ctx context.Context) {
	ticker := time.NewTicker(time.Duration(s.cfg.PollIntervalSec) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.pollNewBlocks(ctx); err != nil {
				s.log.Error("listener: poll error", zap.Error(err))
			}
			// Fix S-08: Also check pending_confirm deposits for enough confirmations
			if err := s.promotePendingConfirms(ctx); err != nil {
				s.log.Error("listener: promote pending confirms error", zap.Error(err))
			}
		}
	}
}

func (s *Service) pollNewBlocks(ctx context.Context) error {
	latestHeader, err := s.httpClient.HeaderByNumber(ctx, nil)
	if err != nil {
		return fmt.Errorf("get latest header: %w", err)
	}
	latestBlock := latestHeader.Number.Uint64()

	fromBlock, err := s.store.GetListenerCursor(s.cfg.StartBlock)
	if err != nil {
		return fmt.Errorf("get cursor: %w", err)
	}

	// Nothing new
	if fromBlock >= latestBlock {
		return nil
	}

	// Cap batch size to 2000 blocks to avoid node timeouts
	toBlock := latestBlock
	if toBlock-fromBlock > 2000 {
		toBlock = fromBlock + 2000
	}

	s.log.Debug("listener: scanning blocks",
		zap.Uint64("from", fromBlock),
		zap.Uint64("to", toBlock),
	)

	query := ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(fromBlock),
		ToBlock:   new(big.Int).SetUint64(toBlock),
		Addresses: []common.Address{s.contractAddr, s.tokenAddr},
	}

	logs, err := s.httpClient.FilterLogs(ctx, query)
	if err != nil {
		return fmt.Errorf("filter logs [%d-%d]: %w", fromBlock, toBlock, err)
	}

	// Fix M-06: Track if any handler failed. Only advance cursor if all succeed.
	var handlerFailed bool
	for _, l := range logs {
		if handleErr := s.handleLog(ctx, l); handleErr != nil {
			s.log.Error("listener: event handling error",
				zap.String("txHash", l.TxHash.Hex()),
				zap.Uint64("block", l.BlockNumber),
				zap.Error(handleErr),
			)
			handlerFailed = true
			// Don't advance cursor past this block
			break
		}
	}

	if handlerFailed {
		// Don't advance cursor — will retry these blocks on next poll
		return nil
	}

	return s.store.SaveListenerCursor(toBlock)
}

// ─── Event Dispatch ───────────────────────────────────────────────────────────

func (s *Service) handleLog(ctx context.Context, l types.Log) error {
	if len(l.Topics) == 0 {
		return nil
	}

	topic := l.Topics[0].Hex()

	switch {
	case l.Address == s.contractAddr && topic == topicDeposited:
		return s.handleDepositedEvent(ctx, l)

	case l.Address == s.tokenAddr && topic == topicTransfer:
		return s.handleTransferEvent(ctx, l)
	}

	return nil
}

// ─── Handler: Deposited(token, user, amount, depositId, source) ───────────────

// handleDepositedEvent processes the canonical Deposited event emitted by
// DepositRelayer for BOTH paths (relayer + direct).
//
// Fix S-05: Use the on-chain depositId (from Topics[3]) to match DB records
// instead of relying solely on txHash. This fixes the chain-breaking scenario
// where txHash was never persisted (S-04).
//
// Fix S-08: Use pending_confirm status and check block confirmations before
// marking as confirmed.
func (s *Service) handleDepositedEvent(ctx context.Context, l types.Log) error {
	// Decode non-indexed fields (amount, source)
	type depositedData struct {
		Amount *big.Int
		Source string
	}
	var data depositedData
	if err := s.relayerABI.UnpackIntoInterface(&data, "Deposited", l.Data); err != nil {
		return fmt.Errorf("unpack Deposited data: %w", err)
	}

	// Decode indexed topics
	// Topics: [0]=eventSig [1]=token [2]=user [3]=depositId
	if len(l.Topics) < 4 {
		s.log.Warn("listener: Deposited event missing topics")
		return nil
	}
	token := common.HexToAddress(l.Topics[1].Hex())
	user := common.HexToAddress(l.Topics[2].Hex())

	// Fix S-05: Extract and use the on-chain depositId
	var depositIDBytes32 [32]byte
	copy(depositIDBytes32[:], l.Topics[3].Bytes())
	onChainDepositIDHex := l.Topics[3].Hex()

	// Try to convert bytes32 back to UUID for DB lookup
	depositUUID := relayer.Bytes32ToUUID(depositIDBytes32)

	s.log.Info("listener: Deposited event",
		zap.String("source", data.Source),
		zap.String("user", user.Hex()),
		zap.String("amount", data.Amount.String()),
		zap.String("depositId", depositUUID),
		zap.String("txHash", l.TxHash.Hex()),
		zap.Uint64("block", l.BlockNumber),
	)

	// Fix S-05: First try to match by depositId (UUID), then by depositId hex, then by txHash
	existingDep, err := s.store.GetDeposit(depositUUID)
	if err != nil {
		// Try by hex depositId
		existingDep, err = s.store.GetDepositByDepositID(onChainDepositIDHex)
	}
	if err != nil {
		// Fallback to txHash for backward compatibility
		existingDep, err = s.store.GetDepositByTxHash(l.TxHash.Hex())
	}

	if err == nil && existingDep != nil {
		// ── Existing record found ────────────────────────────────────────
		if existingDep.Status == store.StatusConfirmed {
			// Already confirmed — skip (idempotent)
			return nil
		}

		// Fix S-08: Check if we have enough confirmations
		confirmed, checkErr := s.hasEnoughConfirmations(ctx, l.BlockNumber)
		if checkErr != nil {
			return fmt.Errorf("check confirmations: %w", checkErr)
		}

		now := time.Now()
		if confirmed {
			// Enough confirmations — mark as confirmed
			// Fix M-03: Use atomic ConfirmDeposit to avoid race
			if err := s.store.ConfirmDeposit(
				existingDep.ID,
				l.BlockNumber,
				l.Index,
				now,
			); err != nil {
				return fmt.Errorf("confirm deposit: %w", err)
			}
			s.log.Info("listener: deposit confirmed via event",
				zap.String("id", existingDep.ID),
				zap.String("source", data.Source),
			)
		} else {
			// Not enough confirmations yet — mark as pending_confirm
			existingDep.Status = store.StatusPendingConfirm
			existingDep.BlockNumber = l.BlockNumber
			existingDep.LogIndex = l.Index
			existingDep.TxHash = l.TxHash.Hex()
			existingDep.DepositID = onChainDepositIDHex
			if err := s.store.UpdateDeposit(existingDep); err != nil {
				return fmt.Errorf("update to pending_confirm: %w", err)
			}
			s.log.Info("listener: deposit pending confirmation",
				zap.String("id", existingDep.ID),
				zap.Uint64("block", l.BlockNumber),
				zap.Uint64("requiredConfirms", s.cfg.RequiredConfirms),
			)
		}
		return nil
	}

	// ── No prior DB record — new deposit (direct transfer or missed relayer) ──
	recordID := fmt.Sprintf("%s:%d", l.TxHash.Hex(), l.Index)

	// Fix S-08: Check confirmations before marking new deposits as confirmed
	confirmed, checkErr := s.hasEnoughConfirmations(ctx, l.BlockNumber)
	if checkErr != nil {
		return fmt.Errorf("check confirmations for new deposit: %w", checkErr)
	}

	status := store.StatusPendingConfirm
	var confirmedAt *time.Time
	if confirmed {
		status = store.StatusConfirmed
		now := time.Now()
		confirmedAt = &now
	}

	dep := &store.Deposit{
		ID:          recordID,
		DepositID:   onChainDepositIDHex, // Fix S-05: Persist the on-chain depositId
		UserAddress: strings.ToLower(user.Hex()),
		TokenAddr:   strings.ToLower(token.Hex()),
		Amount:      data.Amount.String(),
		TxHash:      l.TxHash.Hex(),
		BlockNumber: l.BlockNumber,
		LogIndex:    l.Index,
		Source:      store.DepositSource(data.Source),
		Status:      status,
		ConfirmedAt: confirmedAt,
	}

	if err := s.store.UpsertDeposit(dep); err != nil {
		return fmt.Errorf("upsert deposit: %w", err)
	}
	s.log.Info("listener: new deposit recorded",
		zap.String("id", recordID),
		zap.String("source", data.Source),
		zap.String("user", user.Hex()),
		zap.String("amount", data.Amount.String()),
		zap.String("status", string(status)),
	)
	return nil
}

// ─── Handler: Transfer(from, to, value) ───────────────────────────────────────

// handleTransferEvent watches ERC-20 Transfer events where `to` == our contract.
//
// Fix S-06: We check if the Transfer event belongs to a Relayer PATH A transaction.
// If so, we skip it to avoid creating duplicate "direct" records.
//
// Auto-confirm PATH B: Direct transfers are auto-confirmed after RequiredConfirms
// block confirmations. A confirmed Transfer to our contract with enough depth is
// sufficient proof — no on-chain Deposited event needed. This removes the manual
// admin confirmation step that was previously required.
func (s *Service) handleTransferEvent(ctx context.Context, l types.Log) error {
	// Topics: [0]=sig [1]=from [2]=to
	if len(l.Topics) < 3 {
		return nil
	}

	to := common.HexToAddress(l.Topics[2].Hex())
	if !strings.EqualFold(to.Hex(), s.contractAddr.Hex()) {
		return nil // transfer not to our contract — ignore
	}

	from := common.HexToAddress(l.Topics[1].Hex())

	// Zero-address from = mint event — skip
	if from == (common.Address{}) {
		return nil
	}

	// Fix S-06: Skip transfers that originated from the Relayer's depositWithPermit.
	existingDep, err := s.store.GetDepositByTxHashAndSource(l.TxHash.Hex(), store.SourceRelayer)
	if err == nil && existingDep != nil {
		s.log.Debug("listener: skipping Transfer event from Relayer tx",
			zap.String("txHash", l.TxHash.Hex()),
		)
		return nil
	}

	// Skip if a Deposited event already created a record for this tx
	existingByTx, err := s.store.GetDepositByTxHash(l.TxHash.Hex())
	if err == nil && existingByTx != nil {
		s.log.Debug("listener: Transfer event already covered by Deposited event",
			zap.String("txHash", l.TxHash.Hex()),
		)
		return nil
	}

	type transferData struct {
		Value *big.Int
	}
	var data transferData
	if err := s.transferABI.UnpackIntoInterface(&data, "Transfer", l.Data); err != nil {
		return fmt.Errorf("unpack Transfer data: %w", err)
	}

	s.log.Info("listener: direct Transfer detected",
		zap.String("from", from.Hex()),
		zap.String("amount", data.Value.String()),
		zap.String("txHash", l.TxHash.Hex()),
		zap.Uint64("block", l.BlockNumber),
	)

	// Check if enough block confirmations have elapsed to auto-confirm.
	confirmed, checkErr := s.hasEnoughConfirmations(ctx, l.BlockNumber)
	if checkErr != nil {
		return fmt.Errorf("check confirmations for direct transfer: %w", checkErr)
	}

	status := store.StatusPendingConfirm
	var confirmedAt *time.Time
	if confirmed {
		status = store.StatusConfirmed
		now := time.Now()
		confirmedAt = &now
	}

	recordID := fmt.Sprintf("transfer:%s:%d", l.TxHash.Hex(), l.Index)
	dep := &store.Deposit{
		ID:          recordID,
		UserAddress: strings.ToLower(from.Hex()),
		TokenAddr:   strings.ToLower(s.tokenAddr.Hex()),
		Amount:      data.Value.String(),
		TxHash:      l.TxHash.Hex(),
		BlockNumber: l.BlockNumber,
		LogIndex:    l.Index,
		Source:      store.SourceDirect,
		Status:      status,
		ConfirmedAt: confirmedAt,
	}
	if err := s.store.UpsertDeposit(dep); err != nil {
		return fmt.Errorf("upsert transfer record: %w", err)
	}

	s.log.Info("listener: direct deposit recorded",
		zap.String("id", recordID),
		zap.String("status", string(status)),
		zap.String("user", from.Hex()),
		zap.String("amount", data.Value.String()),
	)
	return nil
}

// ─── Confirmation helpers (S-08) ──────────────────────────────────────────────

// hasEnoughConfirmations checks if a block has enough confirmations.
func (s *Service) hasEnoughConfirmations(ctx context.Context, eventBlock uint64) (bool, error) {
	latestHeader, err := s.httpClient.HeaderByNumber(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("get latest block: %w", err)
	}
	latestBlock := latestHeader.Number.Uint64()

	if latestBlock < eventBlock {
		return false, nil // reorg happened?
	}

	confirmations := latestBlock - eventBlock + 1
	return confirmations >= s.cfg.RequiredConfirms, nil
}

// promotePendingConfirms checks all pending_confirm deposits and promotes them
// to confirmed once enough block confirmations have elapsed.
// Fix S-08: Implements the RequiredConfirms logic that was configured but never used.
func (s *Service) promotePendingConfirms(ctx context.Context) error {
	deposits, err := s.store.ListPendingConfirmDeposits()
	if err != nil {
		return fmt.Errorf("list pending confirms: %w", err)
	}

	if len(deposits) == 0 {
		return nil
	}

	latestHeader, err := s.httpClient.HeaderByNumber(ctx, nil)
	if err != nil {
		return fmt.Errorf("get latest block: %w", err)
	}
	latestBlock := latestHeader.Number.Uint64()

	for _, dep := range deposits {
		if dep.BlockNumber == 0 {
			continue
		}
		if latestBlock < dep.BlockNumber {
			// Block was reorged away — mark as failed
			s.log.Warn("listener: deposit block reorged away",
				zap.String("id", dep.ID),
				zap.Uint64("depositBlock", dep.BlockNumber),
				zap.Uint64("latestBlock", latestBlock),
			)
			dep.Status = store.StatusFailed
			dep.ErrorMsg = fmt.Sprintf("block %d reorged (latest=%d)", dep.BlockNumber, latestBlock)
			if err := s.store.UpdateDeposit(&dep); err != nil {
				s.log.Error("listener: update reorged deposit", zap.Error(err))
			}
			continue
		}

		confirmations := latestBlock - dep.BlockNumber + 1
		if confirmations >= s.cfg.RequiredConfirms {
			now := time.Now()
			if err := s.store.ConfirmDeposit(dep.ID, dep.BlockNumber, dep.LogIndex, now); err != nil {
				s.log.Error("listener: confirm pending deposit", zap.Error(err))
			} else {
				s.log.Info("listener: deposit confirmed after required confirmations",
					zap.String("id", dep.ID),
					zap.Uint64("confirmations", confirmations),
				)
			}
		}
	}
	return nil
}
