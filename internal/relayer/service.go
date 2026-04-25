package relayer

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"go.uber.org/zap"

	"relayer-listener-system/internal/contracts"
	"relayer-listener-system/internal/store"
)

// PermitRequest is the payload from the user's frontend after they sign the permit.
type PermitRequest struct {
	DepositID   string // UUID — becomes depositId on-chain (bytes32)
	UserAddress string
	TokenAddr   string
	Amount      string // wei as decimal string
	Deadline    int64  // unix timestamp
	V           uint8
	R           string // hex 0x-prefixed 32-byte
	S           string // hex 0x-prefixed 32-byte
}

// Service manages the Relayer hot wallet and submits depositWithPermit transactions.
type Service struct {
	client         *ethclient.Client
	contractAddr   common.Address
	privateKey     *ecdsa.PrivateKey
	relayerAddr    common.Address
	parsedABI      abi.ABI
	nonceMgr       *NonceManager
	store          *store.Store
	log            *zap.Logger
	confirmPollSec int
}

func New(
	rpcURL, privKeyHex, contractAddrHex string,
	st *store.Store,
	log *zap.Logger,
) (*Service, error) {
	client, err := ethclient.Dial(rpcURL)
	if err != nil {
		return nil, fmt.Errorf("ethclient dial: %w", err)
	}

	privKey, err := crypto.HexToECDSA(privKeyHex)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	relayerAddr := crypto.PubkeyToAddress(privKey.PublicKey)

	parsedABI, err := abi.JSON(strings.NewReader(contracts.DepositRelayerABI))
	if err != nil {
		return nil, fmt.Errorf("parse ABI: %w", err)
	}

	return &Service{
		client:         client,
		contractAddr:   common.HexToAddress(contractAddrHex),
		privateKey:     privKey,
		relayerAddr:    relayerAddr,
		parsedABI:      parsedABI,
		nonceMgr:       NewNonceManager(client, relayerAddr),
		store:          st,
		log:            log,
		confirmPollSec: 12, // ~1 Ethereum block
	}, nil
}

func (s *Service) RelayerAddress() common.Address { return s.relayerAddr }

// Submit persists → broadcasts → polls confirmation (async).
//
// Fixes applied:
//   - S-04: Recover txHash even on SendTransaction timeout
//   - S-05: Store depositId hex for on-chain matching
//   - M-02: Log all UpdateDeposit errors
//   - M-03: Use atomic ConfirmDeposit, pass depositID not dep pointer
//   - M-04: Left-align UUID in bytes32
func (s *Service) Submit(ctx context.Context, req PermitRequest) error {
	// Fix M-04/S-05: Convert and persist depositId hex for chain↔DB matching.
	_, depositIDHex, err := uuidToBytes32(req.DepositID)
	if err != nil {
		return fmt.Errorf("invalid deposit ID: %w", err)
	}

	dep := &store.Deposit{
		ID:          req.DepositID,
		DepositID:   depositIDHex, // Fix S-05: persist on-chain depositId representation
		UserAddress: strings.ToLower(req.UserAddress),
		TokenAddr:   strings.ToLower(req.TokenAddr),
		Amount:      req.Amount,
		Source:      store.SourceRelayer,
		Status:      store.StatusPending,
	}
	if err := s.store.CreateDeposit(dep); err != nil {
		return fmt.Errorf("persist deposit: %w", err)
	}

	txHash, err := s.sendTx(ctx, req)
	if err != nil {
		s.log.Error("relayer: sendTx error",
			zap.String("depositId", req.DepositID),
			zap.Error(err),
		)

		// Fix S-04: If txHash is empty, tx was never broadcast → true failure.
		if txHash == "" {
			dep.Status = store.StatusFailed
			dep.ErrorMsg = err.Error()
			if updateErr := s.store.UpdateDeposit(dep); updateErr != nil {
				// Fix M-02: Log DB update errors instead of ignoring them
				s.log.Error("relayer: failed to mark deposit as failed in DB",
					zap.String("depositId", req.DepositID),
					zap.Error(updateErr),
				)
			}
			return fmt.Errorf("sendTx: %w", err)
		}

		// Fix S-04: txHash is non-empty — tx may have been broadcast despite error
		// (e.g., network timeout after RPC node received the signed tx).
		// We still persist txHash and mark submitted so the Listener can match it.
		s.log.Warn("relayer: sendTx error but txHash exists — tx may be on-chain",
			zap.String("depositId", req.DepositID),
			zap.String("txHash", txHash),
		)
	}

	dep.TxHash = txHash
	dep.Status = store.StatusSubmitted
	if updateErr := s.store.UpdateDeposit(dep); updateErr != nil {
		// Fix M-02: Log DB update errors
		s.log.Error("relayer: failed to update deposit with txHash",
			zap.String("depositId", req.DepositID),
			zap.String("txHash", txHash),
			zap.Error(updateErr),
		)
		// Don't return — tx is already broadcast; Listener can still catch it.
	}
	s.log.Info("relayer: tx submitted",
		zap.String("depositId", req.DepositID),
		zap.String("txHash", txHash),
	)

	// Fix M-03: Pass depositID string, not the in-memory dep pointer.
	// waitForConfirmation will use atomic ConfirmDeposit to avoid race
	// with the Listener's handleDepositedEvent.
	go s.waitForConfirmation(req.DepositID, txHash)
	return nil
}

// sendTx builds, signs, and broadcasts the depositWithPermit call.
//
// Fix S-04: Returns (txHash, error). txHash may be non-empty even when
// error is non-nil (timeout after broadcast). Caller must handle both.
//
// Fix L-03: Uses EstimateGas with 20% buffer instead of hardcoded 300k.
func (s *Service) sendTx(ctx context.Context, req PermitRequest) (string, error) {
	chainID, err := s.client.NetworkID(ctx)
	if err != nil {
		return "", fmt.Errorf("get chainID: %w", err)
	}

	amount, ok := new(big.Int).SetString(req.Amount, 10)
	if !ok {
		return "", fmt.Errorf("invalid amount: %s", req.Amount)
	}

	rBytes, err := hexToBytes32(req.R)
	if err != nil {
		return "", fmt.Errorf("bad R: %w", err)
	}
	sBytes, err := hexToBytes32(req.S)
	if err != nil {
		return "", fmt.Errorf("bad S: %w", err)
	}
	depositIDBytes, _, err := uuidToBytes32(req.DepositID) // Fix M-04: now returns 3 values
	if err != nil {
		return "", fmt.Errorf("depositId encode: %w", err)
	}

	data, err := s.parsedABI.Pack(
		"depositWithPermit",
		common.HexToAddress(req.TokenAddr),
		common.HexToAddress(req.UserAddress),
		amount,
		big.NewInt(req.Deadline),
		depositIDBytes,
		req.V,
		rBytes,
		sBytes,
	)
	if err != nil {
		return "", fmt.Errorf("abi pack: %w", err)
	}

	// Fix L-03: Use EstimateGas instead of hardcoded 300,000.
	gasLimit, err := s.client.EstimateGas(ctx, ethereum.CallMsg{
		From: s.relayerAddr,
		To:   &s.contractAddr,
		Data: data,
	})
	if err != nil {
		// Fallback to conservative limit if estimation fails
		s.log.Warn("relayer: gas estimation failed, using fallback",
			zap.Error(err),
			zap.Uint64("fallbackGas", 300_000),
		)
		gasLimit = 300_000
	} else {
		// Add 20% buffer to estimated gas
		gasLimit = gasLimit * 120 / 100
	}

	gasPrice, err := s.client.SuggestGasPrice(ctx)
	if err != nil {
		return "", fmt.Errorf("suggest gas price: %w", err)
	}
	// +20% priority tip (kept from original)
	gasPrice = new(big.Int).Div(new(big.Int).Mul(gasPrice, big.NewInt(120)), big.NewInt(100))

	nonce, err := s.nonceMgr.Next(ctx)
	if err != nil {
		return "", err
	}

	tx := types.NewTransaction(nonce, s.contractAddr, big.NewInt(0), gasLimit, gasPrice, data)

	auth, err := bind.NewKeyedTransactorWithChainID(s.privateKey, chainID)
	if err != nil {
		return "", fmt.Errorf("transactor: %w", err)
	}
	signed, err := auth.Signer(s.relayerAddr, tx)
	if err != nil {
		_ = s.nonceMgr.Resync(ctx)
		return "", fmt.Errorf("sign tx: %w", err)
	}

	// Fix S-04: Compute txHash BEFORE SendTransaction so we can return it
	// even if SendTransaction times out.
	txHash := signed.Hash().Hex()

	// Use a timeout context for SendTransaction.
	sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := s.client.SendTransaction(sendCtx, signed); err != nil {
		_ = s.nonceMgr.Resync(sendCtx)
		// Fix S-04: Return txHash WITH the error — caller persists it for Listener recovery
		return txHash, fmt.Errorf("send tx: %w", err)
	}

	return txHash, nil
}

// waitForConfirmation polls receipts until mined or timed out.
//
// Fix M-03: Accepts (depositID, txHash) instead of *store.Deposit pointer.
// Uses atomic ConfirmDeposit to avoid race with the Listener goroutine.
// On timeout, does NOT mark as failed — the Listener may still confirm it.
func (s *Service) waitForConfirmation(depositID, txHash string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	ticker := time.NewTicker(time.Duration(s.confirmPollSec) * time.Second)
	defer ticker.Stop()

	txHashCommon := common.HexToHash(txHash)

	for {
		select {
		case <-ctx.Done():
			// Fix S-04/M-03: Don't mark as failed on timeout.
			// The Listener may still pick up the Deposited event and confirm.
			s.log.Warn("relayer: confirmation timeout — Listener may still confirm",
				zap.String("depositId", depositID),
				zap.String("txHash", txHash),
			)
			return

		case <-ticker.C:
			receipt, err := s.client.TransactionReceipt(ctx, txHashCommon)
			if err != nil {
				continue // not yet mined
			}

			if receipt.Status == types.ReceiptStatusSuccessful {
				// Fix M-03: Use atomic ConfirmDeposit.
				// This is a conditional UPDATE (WHERE status IN submitted/pending_confirm)
				// so if the Listener already confirmed it, this is a no-op.
				now := time.Now()
				if err := s.store.ConfirmDeposit(
					depositID,
					receipt.BlockNumber.Uint64(),
					0, // logIndex not available from receipt polling
					now,
				); err != nil {
					s.log.Error("relayer: ConfirmDeposit failed",
						zap.String("depositId", depositID),
						zap.Error(err),
					)
				} else {
					s.log.Info("relayer: deposit confirmed",
						zap.String("depositId", depositID),
						zap.Uint64("block", receipt.BlockNumber.Uint64()),
					)
				}
				return
			}

			// Reverted — re-read from DB to avoid overwriting Listener updates (M-03).
			dep, getErr := s.store.GetDeposit(depositID)
			if getErr != nil {
				s.log.Error("relayer: failed to read deposit for failure update",
					zap.String("depositId", depositID),
					zap.Error(getErr),
				)
				return
			}
			if dep.Status == store.StatusConfirmed {
				return // Listener already confirmed
			}
			dep.Status = store.StatusFailed
			dep.ErrorMsg = "transaction reverted on-chain"
			dep.BlockNumber = receipt.BlockNumber.Uint64()
			if updateErr := s.store.UpdateDeposit(dep); updateErr != nil {
				// Fix M-02
				s.log.Error("relayer: failed to mark reverted deposit",
					zap.String("depositId", depositID),
					zap.Error(updateErr),
				)
			}
			s.log.Error("relayer: tx reverted", zap.String("depositId", depositID))
			return
		}
	}
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func hexToBytes32(h string) ([32]byte, error) {
	var out [32]byte
	b, err := hex.DecodeString(strings.TrimPrefix(h, "0x"))
	if err != nil {
		return out, err
	}
	if len(b) != 32 {
		return out, fmt.Errorf("expected 32 bytes, got %d", len(b))
	}
	copy(out[:], b)
	return out, nil
}

// uuidToBytes32 converts a UUID string to a 32-byte array for on-chain use.
//
// Fix M-04: LEFT-aligned (UUID bytes in positions 0–15, zeros in 16–31).
// The original used right-align (copy(out[16:], b)) which placed non-zero
// bytes at the end, making the chain↔backend hex representation inconsistent.
//
// Returns (bytes32, hexString, error).
func uuidToBytes32(id string) ([32]byte, string, error) {
	var out [32]byte
	b, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil {
		return out, "", fmt.Errorf("uuid decode: %w", err)
	}
	if len(b) != 16 {
		return out, "", fmt.Errorf("expected 16-byte UUID, got %d", len(b))
	}
	copy(out[:16], b) // LEFT-align: positions 0–15
	return out, "0x" + hex.EncodeToString(out[:]), nil
}

// Bytes32ToUUID converts a left-aligned bytes32 back to a UUID string.
// Fix S-05: Used by the Listener to convert on-chain depositId back to the
// UUID format stored in the DB, enabling precise event→record matching.
func Bytes32ToUUID(b [32]byte) string {
	h := hex.EncodeToString(b[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}
