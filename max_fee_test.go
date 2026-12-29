package rail0

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
)

func TestMaxFeeWei(t *testing.T) {
	key, _ := HexToPrivateKey(payoutTestKey)
	signPayment := func(fields map[string]any, limit *big.Int) error {
		fields["from"] = nil
		want := expectation("void", "")
		want.MaxFeeWei = limit
		_, err := SignTransactionFor(unsignedFor(t, "void", fields), key, want)
		return err
	}
	signPayout := func(fields map[string]any, limit *big.Int) error {
		want := payoutWant()
		want.MaxFeeWei = limit
		_, err := SignPayoutTransfer(unsignedTransfer(t, func(m map[string]any) {
			for k, v := range fields {
				m[k] = v
			}
		}), key, want)
		return err
	}
	// 65000 × 30 gwei. The second fee is beyond uint64 and float64 precision.
	fee, _ := new(big.Int).SetString("1950000000000000", 10)
	huge := json.Number("340282366920938463463374607431768211455")
	hugeFee, _ := new(big.Int).SetString(string(huge), 10)
	hugeFee.Mul(hugeFee, big.NewInt(65000))
	one := big.NewInt(1)

	for name, sign := range map[string]func(map[string]any, *big.Int) error{"payment": signPayment, "payout": signPayout} {
		gas := func(limit, price any) map[string]any {
			return map[string]any{"gas_limit": limit, "max_fee_per_gas": price}
		}
		for _, tc := range []struct {
			name   string
			fields map[string]any
			limit  *big.Int
			want   string
		}{
			{"no limit", gas(65000, 30000000000), nil, ""},
			{"at the limit", gas(65000, 30000000000), fee, ""},
			{"above", gas(65000, 30000000000), new(big.Int).Sub(fee, one),
				"rail0: refusing to sign: the network fee could reach 1950000000000000 wei, above your limit of 1949999999999999"},
			{"huge, at the limit", gas(65000, huge), hugeFee, ""},
			{"huge, above by one", gas(65000, huge), new(big.Int).Sub(hugeFee, one), "above your limit"},
			{"missing gas limit", gas(nil, 1), fee, "no valid gas_limit"},
			{"missing fee", gas(65000, nil), fee, "no valid max_fee_per_gas"},
			{"negative fee", gas(65000, -1), fee, "no valid max_fee_per_gas"},
			{"exponent", gas(65000, json.Number("1e3")), fee, "no valid max_fee_per_gas"},
			{"zero limit", gas(65000, 1), new(big.Int), "above your limit of 0"},
		} {
			err := sign(tc.fields, tc.limit)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("%s, %s: err = %v, want %q", name, tc.name, err, tc.want)
			}
		}
	}
}

// PrepareAndSubmit applies the request's cap and keeps it off the wire.
func TestPrepareAndSubmitMaxFeeWei(t *testing.T) {
	g := newPayoutGateway(t)
	srv := g.server()
	defer srv.Close()
	key, _ := HexToPrivateKey(payoutTestKey)
	req := PreparePayoutRequest{DestinationID: payoutDestID, Amount: "125.50000000", MaxFeeWei: big.NewInt(1)}
	c := NewClient(ClientOptions{BaseURL: srv.URL})
	if _, err := c.Payouts.PrepareAndSubmit(context.Background(), req, key); err == nil || !strings.Contains(err.Error(), "above your limit of 1") {
		t.Errorf("err = %v", err)
	}
	if b, _ := json.Marshal(req); strings.Contains(strings.ToLower(string(b)), "fee") {
		t.Errorf("the cap is in the body: %s", b)
	}
	req.MaxFeeWei = big.NewInt(1950000000000000)
	if _, err := c.Payouts.PrepareAndSubmit(context.Background(), req, key); err != nil {
		t.Errorf("within the cap: %v", err)
	}
}
