package transaction

import (
	"slices"
	"time"
)

type timestampFields uint8

const (
	timestampBoth timestampFields = iota
	timestampMin
	heightOnly
)

type replacementField uint8

const (
	noReplacement replacementField = iota
	replacementNonce
	replacementSequence
)

type builderRoute struct {
	name        string
	endpoints   []string
	builders    []string
	timestamps  timestampFields
	replacement replacementField
	offSlot     bool
	hedgeDelay  time.Duration
}

// The direct routes mirror core-synchronizer's activation delivery. Flashbots
// multiplexing names are sourced from flashbots/dowg builder-registrations.json.
// Regional endpoints are alternatives for one builder, so an ACK can suppress
// its hedge without interrupting the other builders' deliveries.
func mainnetBuilderRoutes() []builderRoute {
	return []builderRoute{
		{name: "flashbots", endpoints: []string{"https://relay.flashbots.net"}, builders: []string{
			"flashbots", "f1b.io", "rsync", "beaverbuild.org", "builder0x69", "Titan", "EigenPhi",
			"Gambit Labs", "payload", "Loki", "JetBuilder", "tbuilder", "bobthebuilder", "BTCS",
			"bloXroute", "Blockbeelder", "Quasar", "Eureka", "Bombora",
		}},
		{name: "beaverbuild", endpoints: []string{"https://rpc.beaverbuild.org"}},
		{name: "buildernet", replacement: replacementNonce, endpoints: []string{
			"https://rpc.buildernet.org", "https://direct-eu.buildernet.org",
			"https://direct-us.buildernet.org", "https://direct-ap.buildernet.org",
		}},
		{name: "titan", timestamps: timestampMin, endpoints: []string{
			"https://rpc.titanbuilder.xyz", "https://eu.rpc.titanbuilder.xyz",
			"https://ap.rpc.titanbuilder.xyz", "https://us.rpc.titanbuilder.xyz",
		}},
		{name: "aqua", replacement: replacementNonce, endpoints: []string{"https://rpc.aquabuilder.online"}},
		{name: "quasar", replacement: replacementSequence, offSlot: true, endpoints: []string{"https://rpc.quasar.win"}},
		{name: "btcs", replacement: replacementSequence, offSlot: true, endpoints: []string{"https://rpc.btcs.com"}},
		{name: "bombora", replacement: replacementSequence, endpoints: []string{
			"https://rpc.bombora.build", "https://eu-rpc.bombora.build",
			"https://us-rpc.bombora.build", "https://ap-rpc.bombora.build",
		}},
		{name: "debuilder", replacement: replacementSequence, endpoints: []string{"https://rpc.debuilder.wtf"}},
		{name: "eureka", replacement: replacementSequence, hedgeDelay: 260 * time.Millisecond,
			endpoints: []string{"https://rpc.eurekabuilder.xyz", "https://rpc-ap.eurekabuilder.xyz"}},
		{name: "bob", endpoints: []string{"https://rpc.bobthebuilder.xyz"}},
		{name: "banana", endpoints: []string{"https://rpc.bananabuild.org"}},
		{name: "ethgas", endpoints: []string{"https://eu.builder.ethgas.com"}},
		{name: "ultrasound", timestamps: heightOnly, endpoints: []string{
			"https://builder-rpc-eu.ultrasound.money", "https://builder-rpc-us.ultrasound.money",
			"https://builder-rpc-jp.ultrasound.money",
		}},
		{name: "boba", timestamps: heightOnly, endpoints: []string{"https://boba-builder.com/searcher/bundle"}},
	}
}

func configuredBuilderRoutes(chainID uint64, endpoints []string) []builderRoute {
	if endpoints == nil {
		if chainID == 1 {
			return mainnetBuilderRoutes()
		}
		return nil
	}
	known := mainnetBuilderRoutes()
	routes := make([]builderRoute, 0, len(endpoints))
	seen := make(map[string]bool, len(endpoints))
	for _, endpoint := range endpoints {
		if seen[endpoint] {
			continue
		}
		seen[endpoint] = true
		route := builderRoute{}
		if chainID == 1 {
			for _, candidate := range known {
				if slices.Contains(candidate.endpoints, endpoint) {
					route = candidate
					break
				}
			}
		}
		route.endpoints = []string{endpoint}
		routes = append(routes, route)
	}
	return routes
}
