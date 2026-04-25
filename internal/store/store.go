package store

import (
	"fmt"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ─── Enums ────────────────────────────────────────────────────────────────────

type DepositStatus string

const (
	StatusPending        DepositStatus = "pending"         // Relayer: received, not yet on-chain
	StatusSubmitted      DepositStatus = "submitted"       // Relayer: tx broadcast to mempool
	StatusPendingConfirm DepositStatus = "pending_confirm" // On-chain, awaiting N confirmations (S-08)
	StatusConfirmed      DepositStatus = "confirmed"       // Confirmed on-chain (both paths)
	StatusFailed         DepositStatus = "failed"          // tx reverted or timed out
)

type DepositSource string

const (
	SourceRelayer DepositSource = "relayer" // came through Relayer + permit path
	SourceDirect  DepositSource = "direct"  // direct transfer caught by Listener
)

// ─── Models ───────────────────────────────────────────────────────────────────

// Deposit represents one deposit event, regardless of which path created it.
type Deposit struct {
	ID          string        `gorm:"primaryKey"` // UUID (relayer) or txHash:logIndex (listener)
	DepositID   string        `gorm:"index"`      // On-chain bytes32 depositId (hex string) — S-05 fix
	UserAddress string        `gorm:"index;not null"`
	TokenAddr   string        `gorm:"not null"`
	Amount      string        `gorm:"not null"` // wei as decimal string
	TxHash      string        `gorm:"index"`
	BlockNumber uint64        // 0 until mined
	LogIndex    uint          // position in block (listener-discovered deposits)
	Source      DepositSource `gorm:"not null"`
	Status      DepositStatus `gorm:"not null;default:pending"`
	ErrorMsg    string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	ConfirmedAt *time.Time
}

// ListenerCursor tracks the highest block the Listener has fully processed.
// Enables resume-on-restart without re-scanning from genesis.
type ListenerCursor struct {
	ID        uint   `gorm:"primaryKey;autoIncrement"`
	LastBlock uint64 `gorm:"not null"`
	UpdatedAt time.Time
}

// ─── Store ────────────────────────────────────────────────────────────────────

// Store wraps the database connection.
// Fix M-12: Uses PostgreSQL instead of SQLite for proper concurrent write support.
type Store struct {
	db *gorm.DB
}

func New(dsn string) (*Store, error) {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := db.AutoMigrate(&Deposit{}, &ListenerCursor{}); err != nil {
		return nil, fmt.Errorf("auto migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// ─── Deposit CRUD ─────────────────────────────────────────────────────────────

func (s *Store) CreateDeposit(d *Deposit) error {
	return s.db.Create(d).Error
}

// UpsertDeposit is used by the Listener — safe to call multiple times for the
// same (txHash, logIndex) without creating duplicates.
func (s *Store) UpsertDeposit(d *Deposit) error {
	return s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"status", "block_number", "tx_hash", "deposit_id", "error_msg", "confirmed_at", "updated_at"}),
	}).Create(d).Error
}

func (s *Store) UpdateDeposit(d *Deposit) error {
	return s.db.Save(d).Error
}

func (s *Store) GetDeposit(id string) (*Deposit, error) {
	var d Deposit
	err := s.db.First(&d, "id = ?", id).Error
	return &d, err
}

// GetDepositByDepositID looks up a deposit by its on-chain bytes32 depositId.
// Fix S-05: enables matching chain events to DB records via depositId instead of txHash.
func (s *Store) GetDepositByDepositID(depositID string) (*Deposit, error) {
	var d Deposit
	err := s.db.First(&d, "deposit_id = ?", depositID).Error
	return &d, err
}

// GetDepositByTxHash returns the first deposit matching the given txHash.
// Fix L-08: also returns source-filtered results to avoid ambiguity with
// multiple records for the same txHash (e.g., relayer vs direct).
func (s *Store) GetDepositByTxHash(txHash string) (*Deposit, error) {
	var d Deposit
	err := s.db.Where("tx_hash = ?", txHash).Order("created_at asc").First(&d).Error
	return &d, err
}

// GetDepositByTxHashAndSource returns a deposit filtered by both txHash and source.
func (s *Store) GetDepositByTxHashAndSource(txHash string, source DepositSource) (*Deposit, error) {
	var d Deposit
	err := s.db.Where("tx_hash = ? AND source = ?", txHash, source).First(&d).Error
	return &d, err
}

func (s *Store) ListDepositsByUser(userAddr string) ([]Deposit, error) {
	var deposits []Deposit
	err := s.db.Where("user_address = ?", userAddr).
		Order("created_at desc").
		Find(&deposits).Error
	return deposits, err
}

// ListDepositsByUserPaginated returns paginated results.
// Fix L-05: prevents unbounded queries.
func (s *Store) ListDepositsByUserPaginated(userAddr string, limit, offset int) ([]Deposit, int64, error) {
	var deposits []Deposit
	var count int64

	query := s.db.Where("user_address = ?", userAddr)
	if err := query.Model(&Deposit{}).Count(&count).Error; err != nil {
		return nil, 0, err
	}

	err := query.Order("created_at desc").
		Limit(limit).
		Offset(offset).
		Find(&deposits).Error
	return deposits, count, err
}

// ListPendingConfirmDeposits returns deposits awaiting block confirmations.
// Used by the Listener to check if enough confirmations have elapsed.
func (s *Store) ListPendingConfirmDeposits() ([]Deposit, error) {
	var deposits []Deposit
	err := s.db.Where("status = ?", StatusPendingConfirm).Find(&deposits).Error
	return deposits, err
}

// ConfirmDeposit atomically sets status to confirmed only if still pending_confirm.
// Fix M-03: Use a conditional update to avoid race between waitForConfirmation and Listener.
func (s *Store) ConfirmDeposit(id string, blockNumber uint64, logIndex uint, confirmedAt time.Time) error {
	result := s.db.Model(&Deposit{}).
		Where("id = ? AND status IN ?", id, []DepositStatus{StatusSubmitted, StatusPendingConfirm}).
		Updates(map[string]interface{}{
			"status":       StatusConfirmed,
			"block_number": blockNumber,
			"log_index":    logIndex,
			"confirmed_at": confirmedAt,
			"updated_at":   time.Now(),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return nil // Already confirmed — idempotent
	}
	return nil
}

// ─── Listener cursor ──────────────────────────────────────────────────────────

// GetListenerCursor returns the last processed block, or startBlock if never set.
func (s *Store) GetListenerCursor(startBlock uint64) (uint64, error) {
	var cursor ListenerCursor
	err := s.db.First(&cursor).Error
	if err == gorm.ErrRecordNotFound {
		return startBlock, nil
	}
	if err != nil {
		return 0, err
	}
	return cursor.LastBlock, nil
}

// SaveListenerCursor persists the latest processed block number.
func (s *Store) SaveListenerCursor(block uint64) error {
	return s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_block", "updated_at"}),
	}).Create(&ListenerCursor{ID: 1, LastBlock: block, UpdatedAt: time.Now()}).Error
}
