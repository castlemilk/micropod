package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestParseExtraSharesValidAndInvalid(t *testing.T) {
	raw := `{
		"version": 1,
		"shares": [
			{"name":"gamma-1","tag":"mp-vol-gamma-1","hostPath":"/Volumes/gamma-systems-1","guestPath":"/Volumes/gamma-systems-1","readOnly":false,"defaultAccess":"deny","required":false},
			{"name":"bad-tag","tag":"wrong","hostPath":"/Volumes/x","guestPath":"/Volumes/x"},
			{"name":"reserved","tag":"mp-vol-reserved","hostPath":"/Volumes/r","guestPath":"/etc/foo"},
			{"name":"hides-ws","tag":"mp-vol-hides-ws","hostPath":"/Users","guestPath":"/Users"},
			{"name":"gamma-1","tag":"mp-vol-gamma-1","hostPath":"/Volumes/dup","guestPath":"/Volumes/dup"},
			{"name":"gamma-2","tag":"mp-vol-gamma-2","hostPath":"/Volumes/gamma-systems-2","guestPath":"/mnt/gamma-2","readOnly":true,"defaultAccess":"ro","required":true}
		]
	}`
	shares, errs := parseExtraShares([]byte(raw), "/Users/benebsworth")
	if len(shares) != 2 {
		t.Fatalf("got %d valid shares, want 2: %+v (errs=%v)", len(shares), shares, errs)
	}
	if shares[0].Name != "gamma-1" || shares[1].Name != "gamma-2" || !shares[1].ReadOnly || !shares[1].Required {
		t.Fatalf("unexpected parsed shares: %+v", shares)
	}
	if len(errs) != 4 {
		t.Fatalf("got %d errors, want 4: %v", len(errs), errs)
	}
}

func TestWriteMountedSharesFile(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "run", "mounted-shares.json")
	in := []mountedShareRecord{
		{Name: "gamma-1", Tag: "mp-vol-gamma-1", HostPath: "/Volumes/gamma-systems-1", GuestPath: "/Volumes/gamma-systems-1", ReadOnly: false},
	}
	if err := writeMountedSharesFile(dst, in); err != nil {
		t.Fatalf("writeMountedSharesFile: %v", err)
	}
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var got []mountedShareRecord
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got) != 1 || got[0] != in[0] {
		t.Fatalf("round-trip mismatch: got %+v want %+v", got, in)
	}
}
