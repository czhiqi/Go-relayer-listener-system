// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import "@openzeppelin/contracts/token/ERC20/extensions/ERC20Permit.sol";
import "@openzeppelin/contracts/access/Ownable.sol";

/// @title PermitToken — ERC-20 + EIP-2612 Permit
/// @notice Supports both Relayer flow (off-chain permit signature) and
///         direct transfers (Listener flow). Any standard ERC-20 works
///         for direct transfers; Permit is only needed for the Relayer path.
contract PermitToken is ERC20, ERC20Permit, Ownable {
    constructor(
        string memory name,
        string memory symbol,
        uint256 initialSupply,
        address owner
    )
        ERC20(name, symbol)
        ERC20Permit(name)
        Ownable(owner)
    {
        _mint(owner, initialSupply * 10 ** decimals());
    }

    function mint(address to, uint256 amount) external onlyOwner {
        _mint(to, amount);
    }
}
