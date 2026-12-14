package deploy

import "testing"

func TestReservedText(t *testing.T) {
	twelve := 12
	if got := reservedText(&twelve); got != "12" {
		t.Fatalf("reserved = %q", got)
	}
	if got := reservedText(nil); got != "none (existing reservation removed)" {
		t.Fatalf("no reservation = %q", got)
	}
}
