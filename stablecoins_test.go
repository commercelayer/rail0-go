package rail0

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestStablecoinAddressesAreChecksummed(t *testing.T) {
	for chain, info := range Stablecoins {
		for symbol, token := range info.Tokens {
			if want := common.HexToAddress(token.Address).Hex(); token.Address != want {
				t.Errorf("%s %s: %s, want the EIP-55 form %s", chain, symbol, token.Address, want)
			}
		}
	}
}

// The address listed until v1.13.1 had no contract behind it.
func TestCeloUSDCAddress(t *testing.T) {
	celo, _ := ChainInfo("celo")
	if got := celo.Tokens["USDC"].Address; got != "0xcebA9300f2b948710d2653dD7B07f33A8B32118C" {
		t.Errorf("USDC on Celo = %s", got)
	}
}

func TestArcMainnetStablecoins(t *testing.T) {
	arc, ok := ChainInfo("arc")
	if !ok || arc.ChainID != 5042 || len(arc.Tokens) != 2 {
		t.Fatalf("arc = %+v", arc)
	}
	for symbol, address := range map[string]string{
		"USDC": "0x3600000000000000000000000000000000000000",
		"EURC": "0xbEf5f6d51CB62b58e6A8f77868681825C6fe21c1",
	} {
		if tok := arc.Tokens[symbol]; tok.Address != address || tok.Decimals != 6 || !tok.EIP3009 {
			t.Errorf("%s = %+v", symbol, tok)
		}
	}
}
