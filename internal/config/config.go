package config

import (
	"log"
	"os"
	"strconv"

	"github.com/joho/godotenv"
)

type Config struct {
	// Ethereum
	RPCURL          string
	WSRPCURL        string // WebSocket URL for Listener log subscriptions
	RelayerPrivKey  string // hex, no 0x prefix — use KMS/HSM in production (M-05)
	RelayerContract string // deployed DepositRelayer address
	TokenAddress    string // whitelisted ERC-20

	// Listener
	ListenerStartBlock uint64 // block to start scanning from (0 = latest)
	ListenerConfirms   uint64 // required confirmations before crediting (default: 1)
	ListenerPollSec    int    // fallback poll interval when WebSocket unavailable

	// Server
	ServerPort string

	// DB — PostgreSQL connection string (fixes M-12: SQLite concurrency issues)
	DBDSN string
}

func Load() *Config {
	if err := godotenv.Load(); err != nil {
		log.Println("No .env file, reading environment directly")
	}

	return &Config{
		RPCURL:             mustEnv("ETH_RPC_URL"),
		WSRPCURL:           getEnv("ETH_WS_URL", ""),
		RelayerPrivKey:     mustEnv("RELAYER_PRIVATE_KEY"),
		RelayerContract:    mustEnv("RELAYER_CONTRACT_ADDRESS"),
		TokenAddress:       mustEnv("TOKEN_ADDRESS"),
		ListenerStartBlock: mustParseUint64(getEnv("LISTENER_START_BLOCK", "0")),
		ListenerConfirms:   mustParseUint64(getEnv("LISTENER_CONFIRMS", "1")),
		ListenerPollSec:    mustParseInt(getEnv("LISTENER_POLL_SEC", "12")),
		ServerPort:         getEnv("SERVER_PORT", "8080"),
		DBDSN:              mustEnv("DB_DSN"),
	}
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("Required env var %s is not set", key)
	}
	return v
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// Fix L-07: fail loudly on parse errors instead of silently returning 0.
func mustParseUint64(s string) uint64 {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		log.Fatalf("Failed to parse uint64 from %q: %v", s, err)
	}
	return v
}

func mustParseInt(s string) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		log.Fatalf("Failed to parse int from %q: %v", s, err)
	}
	return v
}
