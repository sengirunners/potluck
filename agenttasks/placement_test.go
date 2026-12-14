package agenttasks

import (
	"errors"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
)

func TestCheckPlacement(t *testing.T) {
	ok := "sha256:" + strings.Repeat("a", 64)
	for _, p := range []computeapi.BoxPlacement{{}, {VM: true}, {ImageDigest: ok}, {ImageDigest: ok, VM: true}} {
		if err := CheckPlacement(p); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	for _, d := range []string{"sha256:" + strings.Repeat("A", 64), "sha256:abc", "sha512:" + strings.Repeat("a", 64), ok + " ", "x" + ok} {
		var pe *PlacementError
		if err := CheckPlacement(computeapi.BoxPlacement{ImageDigest: d}); !errors.As(err, &pe) {
			t.Errorf("%q: %v", d, err)
		}
	}
}

// VerifyReceipt passes only a receipt that proves what was asked; nothing
// it cannot read as that (no receipt, an empty or other digest, no VM).
func TestVerifyReceipt(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		want computeapi.BoxPlacement
		got  *computeapi.BoxPlacementReceipt
		ok   bool
	}{
		{computeapi.BoxPlacement{ImageDigest: d, VM: true}, &computeapi.BoxPlacementReceipt{ImageDigest: d, VM: true}, true},
		{computeapi.BoxPlacement{ImageDigest: d}, &computeapi.BoxPlacementReceipt{ImageDigest: d}, true},
		{computeapi.BoxPlacement{VM: true}, &computeapi.BoxPlacementReceipt{ImageDigest: other, VM: true}, true},
		{computeapi.BoxPlacement{ImageDigest: d, VM: true}, &computeapi.BoxPlacementReceipt{ImageDigest: d, VM: true, Replayed: true, Host: "h"}, true},
		{computeapi.BoxPlacement{ImageDigest: d, VM: true}, nil, false},
		{computeapi.BoxPlacement{VM: true}, nil, false},
		{computeapi.BoxPlacement{ImageDigest: d}, &computeapi.BoxPlacementReceipt{ImageDigest: other}, false},
		{computeapi.BoxPlacement{ImageDigest: d}, &computeapi.BoxPlacementReceipt{}, false},
		{computeapi.BoxPlacement{ImageDigest: d, VM: true}, &computeapi.BoxPlacementReceipt{ImageDigest: d}, false},
		{computeapi.BoxPlacement{VM: true}, &computeapi.BoxPlacementReceipt{ImageDigest: d}, false},
	} {
		err := VerifyReceipt(tc.want, tc.got)
		var pe *PlacementError
		if (err == nil) != tc.ok || err != nil && !errors.As(err, &pe) {
			t.Errorf("want %+v got %+v: %v", tc.want, tc.got, err)
		}
	}
}
