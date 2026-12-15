// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

// Local lifecycle fixture only. Minting, vault registration and fulfillment are
// deliberately permissionless to keep issuer administration outside this test.
contract FixtureShare {
    mapping(address => uint256) public balanceOf;
    mapping(address => mapping(address => uint256)) public allowance;
    mapping(address => address) public vault;

    function totalSupply() external pure returns (uint256) { return 1e18; }
    function mint(address account, uint256 amount) external { balanceOf[account] += amount; }
    function setVault(address asset, address newVault) external { vault[asset] = newVault; }
    function approve(address spender, uint256 amount) external returns (bool) {
        require(amount == 0 || allowance[msg.sender][spender] == 0);
        allowance[msg.sender][spender] = amount;
        return true;
    }
    function transferFrom(address from, address to, uint256 amount) external returns (bool) {
        allowance[from][msg.sender] -= amount;
        balanceOf[from] -= amount;
        balanceOf[to] += amount;
        return true;
    }
}

interface IFixtureOutput {
    function transfer(address to, uint256 amount) external returns (bool);
}

contract FixtureAsyncIssuer {
    address public immutable asset;
    address public immutable share;
    mapping(address => uint256) public pendingShares;
    mapping(address => uint256) public maxRedeem;
    uint256 public requestCount;
    uint256 public claimCount;

    constructor(address newAsset, address newShare) { asset = newAsset; share = newShare; }

    function requestRedeem(uint256 shares, address controller, address owner) external returns (uint256) {
        require(msg.sender == owner && owner == controller && shares > 0);
        require(FixtureShare(share).transferFrom(owner, address(this), shares));
        pendingShares[controller] += shares;
        return ++requestCount;
    }

    function finalize(address controller) external {
        maxRedeem[controller] += pendingShares[controller];
        pendingShares[controller] = 0;
    }

    function claimableRedeemRequest(uint256, address controller) external view returns (uint256) {
        return maxRedeem[controller];
    }

    function redeem(uint256 shares, address receiver, address controller) external returns (uint256 assets) {
        require(msg.sender == controller && receiver == controller && shares > 0);
        maxRedeem[controller] -= shares;
        assets = shares * 2;
        require(IFixtureOutput(asset).transfer(receiver, assets));
        ++claimCount;
    }
}

// Local InfiniFi double. Install its runtime separately at the gateway, module
// and controller addresses. The test sets accrued iUSD and funds USDC explicitly.
contract FixtureInfiniFi {
    struct Position { uint256 shares; uint32 fromEpoch; uint32 toEpoch; uint256 weight; uint256 decrease; }
    mapping(bytes32 => Position) public positions;
    mapping(bytes32 => uint256) private balances;
    mapping(uint32 => FixtureShare) public lock;
    mapping(address => uint256) public queued;
    mapping(address => uint256) public userPendingClaims;
    FixtureShare constant IUSD = FixtureShare(0x48f9e38f3070AD8945DFEae3FA70987722E3D89c);
    FixtureShare constant USDC = FixtureShare(0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48);
    FixtureInfiniFi constant MODULE = FixtureInfiniFi(0x7092A43aE5407666C78dBEA657a1891f42b3dFcc);
    FixtureInfiniFi constant REDEEMER = FixtureInfiniFi(0xCb1747E89a43DEdcF4A2b831a0D94859EFeC7601);

    function getAddress(string calldata name) external pure returns (address) {
        if (keccak256(bytes(name)) == keccak256("lockingController")) return 0x1d95cC100D6Cd9C7BbDbD7Cb328d99b3D6037fF7;
        require(keccak256(bytes(name)) == keccak256("redeemController"));
        return address(REDEEMER);
    }

    function buckets(uint32 epochs) external view returns (address, uint256, uint256) {
        return (address(lock[epochs]), 1e18, 1e18);
    }
    function receiptToAsset(uint256 amount) external pure returns (uint256) { return amount / 1e12; }

    function setLock(uint32 epochs, FixtureShare token) external { lock[epochs] = token; }
    function startUnwinding(uint256 amount, uint32 epochs) external {
        require(amount != 0 && lock[epochs].transferFrom(msg.sender, address(this), amount));
        MODULE.open(msg.sender, amount, epochs);
    }

    function open(address owner, uint256 amount, uint32 epochs) external {
        bytes32 id = keccak256(abi.encode(owner, block.timestamp));
        require(positions[id].shares == 0);
        uint32 start = uint32((block.timestamp - 3 days) / 1 weeks) + 1;
        positions[id] = Position(amount, start, start + epochs, 0, 0);
        balances[id] = amount;
    }

    function setBalance(address owner, uint256 timestamp, uint256 amount) external {
        balances[keccak256(abi.encode(owner, timestamp))] = amount;
    }

    function balanceOf(address owner, uint256 timestamp) external view returns (uint256) {
        return balances[keccak256(abi.encode(owner, timestamp))];
    }

    function withdraw(uint256 timestamp) external { MODULE.release(msg.sender, timestamp); }
    function release(address owner, uint256 timestamp) external {
        bytes32 id = keccak256(abi.encode(owner, timestamp));
        require(positions[id].shares > 0 && (block.timestamp - 3 days) / 1 weeks >= positions[id].toEpoch);
        uint256 amount = balances[id];
        delete positions[id];
        delete balances[id];
        IUSD.mint(owner, amount);
    }

    function redeem(address to, uint256 amount, uint256 minAssetsOut) external returns (uint256) {
        require(to == msg.sender && minAssetsOut == 0 && amount > 0);
        require(IUSD.transferFrom(msg.sender, address(this), amount));
        REDEEMER.enqueue(to, amount);
        return 0;
    }

    function enqueue(address owner, uint256 amount) external { queued[owner] += amount; }
    function fund(address owner, uint256 usdc) external {
        queued[owner] -= usdc * 1e12;
        userPendingClaims[owner] += usdc;
    }

    function claimRedemption() external { REDEEMER.pay(msg.sender); }
    function pay(address owner) external {
        require(userPendingClaims[owner] > 0);
        uint256 amount = userPendingClaims[owner];
        delete userPendingClaims[owner];
        USDC.mint(owner, amount);
    }
}
