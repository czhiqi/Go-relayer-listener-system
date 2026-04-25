// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import "@openzeppelin/contracts/token/ERC20/extensions/IERC20Permit.sol";
import "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import "@openzeppelin/contracts/access/Ownable.sol";
import "@openzeppelin/contracts/utils/ReentrancyGuard.sol";

/// @title DepositRelayer
/// @notice Handles two deposit paths:
///
///   PATH A — Relayer (gasless for user):
///     User signs EIP-2612 permit off-chain.
///     Relayer backend calls depositWithPermit() on their behalf.
///     Emits: Deposited(source="relayer")
///
///   PATH B — Direct Transfer (Listener-only):
///     User transfers tokens directly to this contract (standard ERC-20 transfer).
///     The Listener service detects the Transfer event on-chain and credits
///     the deposit automatically. No on-chain notify call is needed.
///
///   The Listener watches for ALL Deposited + Transfer events as the
///   audit/fallback layer.
contract DepositRelayer is Ownable, ReentrancyGuard {
    using SafeERC20 for IERC20;

    // ── Events ───────────────────────────────────────────────────────────────
    /// @notice Emitted for every confirmed deposit regardless of path.
    ///         The `source` field lets the backend distinguish Relayer vs Direct.
    event Deposited(
        address indexed token,
        address indexed user,
        uint256 amount,
        bytes32 indexed depositId,
        string  source           // "relayer" | "direct"
    );

    event TokenWhitelisted(address indexed token, bool allowed);
    event RelayerUpdated(address indexed oldRelayer, address indexed newRelayer);

    // ── State ─────────────────────────────────────────────────────────────────
    mapping(address => bool)    public whitelistedTokens;
    mapping(bytes32 => bool)    public processedDeposits;   // replay guard

    /// @notice The designated relayer address allowed to call depositWithPermit.
    ///         Fixes M-14: restricts depositWithPermit to prevent front-running.
    address public relayer;

    // ── Constructor ──────────────────────────────────────────────────────────
    constructor(address owner, address _relayer) Ownable(owner) {
        require(_relayer != address(0), "DepositRelayer: zero relayer");
        relayer = _relayer;
        emit RelayerUpdated(address(0), _relayer);
    }

    // ── Modifiers ────────────────────────────────────────────────────────────
    modifier onlyWhitelisted(address token) {
        require(whitelistedTokens[token], "DepositRelayer: token not whitelisted");
        _;
    }

    /// @notice Fix M-14: Only the designated relayer can call depositWithPermit.
    modifier onlyRelayer() {
        require(msg.sender == relayer, "DepositRelayer: caller is not relayer");
        _;
    }

    // ── Admin ─────────────────────────────────────────────────────────────────
    function setTokenWhitelist(address token, bool allowed) external onlyOwner {
        whitelistedTokens[token] = allowed;
        emit TokenWhitelisted(token, allowed);
    }

    function setRelayer(address _relayer) external onlyOwner {
        require(_relayer != address(0), "DepositRelayer: zero relayer");
        emit RelayerUpdated(relayer, _relayer);
        relayer = _relayer;
    }

    /// @notice Fix L-01: Use SafeERC20.safeTransfer for non-standard tokens.
    function withdrawTokens(address token, address to, uint256 amount) external onlyOwner {
        IERC20(token).safeTransfer(to, amount);
    }

    /// @notice Fix L-02: Use low-level call instead of address.transfer (2300 gas limit).
    function rescueETH(address payable to) external onlyOwner {
        (bool success, ) = to.call{value: address(this).balance}("");
        require(success, "DepositRelayer: ETH transfer failed");
    }

    // ── PATH A: Relayer ───────────────────────────────────────────────────────
    /// @notice Called by the Relayer backend. User never pays gas.
    ///         Atomically: permit → transferFrom → emit Deposited(source="relayer")
    ///         Fix M-14: Restricted to onlyRelayer to prevent front-running of depositId.
    function depositWithPermit(
        address  token,
        address  user,
        uint256  amount,
        uint256  deadline,
        bytes32  depositId,
        uint8    v,
        bytes32  r,
        bytes32  s
    )
        external
        nonReentrant
        onlyRelayer
        onlyWhitelisted(token)
    {
        require(!processedDeposits[depositId], "DepositRelayer: already processed");
        require(amount > 0, "DepositRelayer: amount zero");

        processedDeposits[depositId] = true;

        // Apply permit (allowance: user → this contract)
        IERC20Permit(token).permit(user, address(this), amount, deadline, v, r, s);

        // Pull tokens — use safeTransferFrom for non-standard token compat
        IERC20(token).safeTransferFrom(user, address(this), amount);

        emit Deposited(token, user, amount, depositId, "relayer");
    }

    // ── PATH B ────────────────────────────────────────────────────────────────
    // PATH B is handled entirely off-chain by the Listener service.
    // The Listener detects ERC-20 Transfer events where `to` == this contract
    // and credits the deposit in the backend database.
    //
    // The old notifyDeposit() / recordIncoming() / pendingDirectDeposits pattern
    // has been removed because:
    //   - Standard ERC-20 transfer() does not trigger receiver callbacks (S-02/S-03)
    //   - recordIncoming() required msg.sender == token, which standard ERC-20
    //     never satisfies
    //   - The entire PATH B on-chain confirmation path was dead code
    //
    // If on-chain confirmation for direct transfers is desired in the future,
    // consider using ERC-677 transferAndCall or having the user call a separate
    // registerDirectDeposit(depositId) function after transferring.

    // ── View helpers ──────────────────────────────────────────────────────────
    // (removed getPendingDirectDeposit — no longer applicable)

    /// @notice Allow the contract to receive ETH (for rescueETH).
    receive() external payable {}
}
