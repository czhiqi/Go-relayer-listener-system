package relayer

import (
	"context"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// NonceManager provides concurrent-safe nonce management for the Relayer wallet.
// It caches the pending nonce and increments locally to avoid RPC round-trips
// on every transaction, resyncing with the node when errors occur.
type NonceManager struct {
	client      *ethclient.Client
	addr        common.Address
	mu          sync.Mutex
	nonce       uint64
	initialized bool
}

func NewNonceManager(client *ethclient.Client, addr common.Address) *NonceManager {
	return &NonceManager{client: client, addr: addr}
}

// Next returns the next available nonce, initializing from the node if needed.
func (nm *NonceManager) Next(ctx context.Context) (uint64, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	if !nm.initialized {
		pending, err := nm.client.PendingNonceAt(ctx, nm.addr)
		if err != nil {
			return 0, err
		}
		nm.nonce = pending
		nm.initialized = true
	}

	nonce := nm.nonce
	nm.nonce++
	return nonce, nil
}

// Resync forces the nonce manager to re-fetch the pending nonce from the node.
// Call this after a transaction fails to avoid nonce gaps.
func (nm *NonceManager) Resync(ctx context.Context) error {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	pending, err := nm.client.PendingNonceAt(ctx, nm.addr)
	if err != nil {
		return err
	}
	nm.nonce = pending
	nm.initialized = true
	return nil
}
