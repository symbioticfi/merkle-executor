#!/usr/bin/env sh
set -eu
cd "$(dirname "$0")/.."
ABIGEN=${ABIGEN:-abigen}
case "$("$ABIGEN" --version)" in
    "abigen version 1.17.11"*) ;;
    *) echo "abigen 1.17.11 is required" >&2; exit 1 ;;
esac
for spec in AccessManager:accessmanager RecipeExecutor:recipeexecutor MerkleAccount:merkleaccount ERC20:erc20 LiquidLaneReactor:liquidlanereactor MerklDistributor:merkldistributor Multicall3:multicall3 CowSettlement:cowsettlement DelegatedAccount:delegatedaccount RecipeCapability:recipecapability ThreeFRequest:threefrequest ThreeFRequestsFactory:threefrequestsfactory NativeClaims:nativeclaims Iris:iris InfiniFi:infinifi StrategyDirectory:strategydirectory; do
    contract=${spec%:*}
    package=${spec#*:}
    mkdir -p "bindings/$package"
    "$ABIGEN" --v2 --abi "abi/$contract.json" --pkg "$package" --type "$contract" --out "bindings/$package/$contract.go"
done
