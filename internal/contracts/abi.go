package contracts

// DepositRelayerABI is the ABI for DepositRelayer.sol
// Fix I-01: Removed unused notifyDeposit and processedDeposits entries
// (notifyDeposit was dead code per S-02, removed from contract).
const DepositRelayerABI = `[
  {
    "type": "constructor",
    "inputs": [
      {"name": "owner",   "type": "address", "internalType": "address"},
      {"name": "_relayer", "type": "address", "internalType": "address"}
    ],
    "stateMutability": "nonpayable"
  },
  {
    "type": "function",
    "name": "depositWithPermit",
    "inputs": [
      {"name": "token",     "type": "address", "internalType": "address"},
      {"name": "user",      "type": "address", "internalType": "address"},
      {"name": "amount",    "type": "uint256", "internalType": "uint256"},
      {"name": "deadline",  "type": "uint256", "internalType": "uint256"},
      {"name": "depositId", "type": "bytes32", "internalType": "bytes32"},
      {"name": "v",         "type": "uint8",   "internalType": "uint8"},
      {"name": "r",         "type": "bytes32", "internalType": "bytes32"},
      {"name": "s",         "type": "bytes32", "internalType": "bytes32"}
    ],
    "outputs": [],
    "stateMutability": "nonpayable"
  },
  {
    "type": "event",
    "name": "Deposited",
    "inputs": [
      {"name": "token",     "type": "address", "indexed": true,  "internalType": "address"},
      {"name": "user",      "type": "address", "indexed": true,  "internalType": "address"},
      {"name": "amount",    "type": "uint256", "indexed": false, "internalType": "uint256"},
      {"name": "depositId", "type": "bytes32", "indexed": true,  "internalType": "bytes32"},
      {"name": "source",    "type": "string",  "indexed": false, "internalType": "string"}
    ],
    "anonymous": false
  },
  {
    "type": "event",
    "name": "TokenWhitelisted",
    "inputs": [
      {"name": "token",   "type": "address", "indexed": true,  "internalType": "address"},
      {"name": "allowed", "type": "bool",    "indexed": false, "internalType": "bool"}
    ],
    "anonymous": false
  },
  {
    "type": "event",
    "name": "RelayerUpdated",
    "inputs": [
      {"name": "oldRelayer", "type": "address", "indexed": true,  "internalType": "address"},
      {"name": "newRelayer", "type": "address", "indexed": true,  "internalType": "address"}
    ],
    "anonymous": false
  }
]`

// ERC20TransferABI — minimal ABI for the Transfer event (used by Listener)
const ERC20TransferABI = `[
  {
    "type": "event",
    "name": "Transfer",
    "inputs": [
      {"name": "from",  "type": "address", "indexed": true,  "internalType": "address"},
      {"name": "to",    "type": "address", "indexed": true,  "internalType": "address"},
      {"name": "value", "type": "uint256", "indexed": false, "internalType": "uint256"}
    ],
    "anonymous": false
  }
]`
