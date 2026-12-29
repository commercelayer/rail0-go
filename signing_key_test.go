package rail0

import (
	"strings"
	"testing"
)

// The error of a bad key never shows any of it.
func TestHexToPrivateKeyIsStrictAndQuiet(t *testing.T) {
	good := strings.Repeat("ab", 32)
	for _, k := range []string{good, "0x" + good} {
		if b, err := HexToPrivateKey(k); err != nil || len(b) != 32 {
			t.Errorf("a valid key was refused: %v", err)
		}
	}
	want := "rail0: invalid private key: it must be 64 hex characters, with or without 0x"
	for _, k := range []string{"", "0x", good[:62], good + "ab", good[:63] + "Z", good[:63], "0x0x" + good, " " + good} {
		if _, err := HexToPrivateKey(k); err == nil || err.Error() != want {
			t.Errorf("err = %v", err)
		}
	}
}
