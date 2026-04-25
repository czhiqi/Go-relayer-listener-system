/**
 * Frontend SDK (TypeScript + ethers v6)
 *
 * Two deposit paths:
 *   PATH A — Relayer (gasless): sign permit → POST to backend
 *   PATH B — Direct transfer: token.transfer() → Listener auto-detects
 *
 * The Listener covers Path B automatically. No on-chain notifyDeposit() needed.
 */

import { ethers, BrowserProvider, Contract } from "ethers";

// ─── Configuration ────────────────────────────────────────────────────────────

// Fix M-13: Use configurable values instead of hardcoded placeholders.
// These must be set before calling any SDK function.
export interface DepositSDKConfig {
  backendUrl: string;
  tokenAddress: string;
  relayerContract: string;
  apiKey?: string; // Fix M-11: API key for authenticated requests
}

let _config: DepositSDKConfig | null = null;

/**
 * Initialize the SDK with deployment-specific addresses and URLs.
 * Must be called before using any other SDK function.
 */
export function initDepositSDK(config: DepositSDKConfig): void {
  if (!config.backendUrl || !config.tokenAddress || !config.relayerContract) {
    throw new Error("DepositSDK: backendUrl, tokenAddress, and relayerContract are required");
  }
  _config = config;
}

function getConfig(): DepositSDKConfig {
  if (!_config) {
    throw new Error("DepositSDK: call initDepositSDK() before using the SDK");
  }
  return _config;
}

function getHeaders(): Record<string, string> {
  const config = getConfig();
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
  };
  if (config.apiKey) {
    headers["X-API-Key"] = config.apiKey;
  }
  return headers;
}

const ERC20_ABI = [
  "function name() view returns (string)",
  "function nonces(address owner) view returns (uint256)",
  "function decimals() view returns (uint8)",
  "function transfer(address to, uint256 amount) returns (bool)",
];

// ─── PATH A: Relayer (gasless for user) ──────────────────────────────────────

/**
 * User signs EIP-2612 permit off-chain.
 * Backend's Relayer submits the tx and pays gas.
 * Returns immediately with deposit_id; poll for status.
 */
export async function depositViaRelayer(amountHuman: string) {
  const config = getConfig();
  const provider = new BrowserProvider(window.ethereum);
  const signer   = await provider.getSigner();
  const user     = await signer.getAddress();
  const token    = new Contract(config.tokenAddress, ERC20_ABI, provider);

  const decimals: number = await token.decimals();
  const amountWei = ethers.parseUnits(amountHuman, decimals).toString();
  const nonce: bigint = await token.nonces(user);
  const tokenName: string = await token.name();
  const { chainId } = await provider.getNetwork();
  const deadline = Math.floor(Date.now() / 1000) + 1800; // 30 min

  const domain = {
    name: tokenName,
    version: "1",
    chainId,
    verifyingContract: config.tokenAddress,
  };

  const types = {
    Permit: [
      { name: "owner",    type: "address" },
      { name: "spender",  type: "address" },
      { name: "value",    type: "uint256" },
      { name: "nonce",    type: "uint256" },
      { name: "deadline", type: "uint256" },
    ],
  };

  const value = {
    owner:    user,
    spender:  config.relayerContract,
    value:    amountWei,
    nonce,
    deadline,
  };

  // MetaMask popup — user signs, does NOT pay gas
  const sig = await signer.signTypedData(domain, types, value);
  const { v, r, s } = ethers.Signature.from(sig);

  const res = await fetch(`${config.backendUrl}/api/v1/deposits`, {
    method: "POST",
    headers: getHeaders(),
    body: JSON.stringify({
      user_address:  user,
      token_address: config.tokenAddress,
      amount:        amountWei,
      deadline,
      v, r, s,
    }),
  });

  if (!res.ok) {
    const err = await res.json();
    throw new Error(err.error ?? "Relay failed");
  }

  return res.json(); // { deposit_id, status: "submitted", tx_hash }
}

// ─── PATH B: Direct Transfer (Listener fallback) ─────────────────────────────

/**
 * User sends tokens directly to the DepositRelayer contract.
 * The Listener will detect the Transfer event and credit the deposit.
 *
 * Note: Since notifyDeposit() has been removed, direct transfers are
 * detected purely by the Listener watching Transfer events. They will
 * appear as status="pending" until confirmed by admin or automated process.
 */
export async function depositDirect(amountHuman: string) {
  const config = getConfig();
  const provider = new BrowserProvider(window.ethereum);
  const signer   = await provider.getSigner();
  const token    = new Contract(config.tokenAddress, ERC20_ABI, signer);

  const decimals: number = await token.decimals();
  const amountWei = ethers.parseUnits(amountHuman, decimals);

  // User pays gas for this transfer
  const tx = await token.transfer(config.relayerContract, amountWei);
  console.log("Direct transfer tx:", tx.hash);

  const receipt = await tx.wait(1);
  console.log("Confirmed in block:", receipt.blockNumber);

  // The Listener will detect this within ~1 block (~12s on mainnet).
  // Poll GET /api/v1/deposits?user=0x...&source=direct to verify.
  return { txHash: tx.hash, blockNumber: receipt.blockNumber };
}

// ─── Polling helper ───────────────────────────────────────────────────────────

/**
 * Poll a specific deposit until confirmed or failed.
 * Fix L-09: Added error handling, max retries, and timeout.
 */
export async function pollDeposit(
  depositId: string,
  options?: {
    intervalMs?: number;
    maxRetries?: number;
    onUpdate?: (status: string) => void;
  }
): Promise<{ status: string; tx_hash?: string; block_number?: number }> {
  const config = getConfig();
  const intervalMs = options?.intervalMs ?? 5000;
  const maxRetries = options?.maxRetries ?? 120; // 10 minutes at 5s interval

  let retries = 0;
  let consecutiveErrors = 0;
  const maxConsecutiveErrors = 5;

  return new Promise((resolve, reject) => {
    const interval = setInterval(async () => {
      retries++;

      if (retries > maxRetries) {
        clearInterval(interval);
        reject(new Error(`Polling timed out after ${maxRetries} attempts`));
        return;
      }

      try {
        const res = await fetch(
          `${config.backendUrl}/api/v1/deposits/${depositId}`,
          { headers: getHeaders() }
        );

        if (!res.ok) {
          consecutiveErrors++;
          console.warn(`Poll attempt ${retries} failed: HTTP ${res.status}`);
          if (consecutiveErrors >= maxConsecutiveErrors) {
            clearInterval(interval);
            reject(new Error(`Polling failed: ${maxConsecutiveErrors} consecutive errors`));
          }
          return;
        }

        consecutiveErrors = 0; // Reset on success
        const dep = await res.json();

        if (options?.onUpdate) {
          options.onUpdate(dep.status);
        }

        if (dep.status === "confirmed") {
          clearInterval(interval);
          resolve({
            status: dep.status,
            tx_hash: dep.tx_hash,
            block_number: dep.block_number,
          });
        } else if (dep.status === "failed") {
          clearInterval(interval);
          reject(new Error(`Deposit failed: ${dep.error || "unknown reason"}`));
        }
        // Otherwise keep polling (pending, submitted, pending_confirm)
      } catch (err) {
        consecutiveErrors++;
        console.error(`Poll attempt ${retries} error:`, err);
        if (consecutiveErrors >= maxConsecutiveErrors) {
          clearInterval(interval);
          reject(new Error(`Polling failed: ${maxConsecutiveErrors} consecutive network errors`));
        }
      }
    }, intervalMs);
  });
}

/**
 * List all deposits for a user (both Relayer + direct).
 * Supports pagination.
 */
export async function listDeposits(
  userAddress: string,
  options?: {
    source?: "relayer" | "direct";
    limit?: number;
    offset?: number;
  }
) {
  const config = getConfig();
  const url = new URL(`${config.backendUrl}/api/v1/deposits`);
  url.searchParams.set("user", userAddress);
  if (options?.source) url.searchParams.set("source", options.source);
  if (options?.limit) url.searchParams.set("limit", String(options.limit));
  if (options?.offset) url.searchParams.set("offset", String(options.offset));

  const res = await fetch(url.toString(), { headers: getHeaders() });
  if (!res.ok) {
    throw new Error(`Failed to list deposits: HTTP ${res.status}`);
  }
  return res.json(); // { deposits: [...], count: N, total: N, limit: N, offset: N }
}
