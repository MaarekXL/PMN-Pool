package keryxstratum

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestHardenedRuntimeKeepsKeysAndPaymentsSeparated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this test checks Unix file permissions")
	}
	key := filepath.Join(t.TempDir(), "escrow.key")
	if err := os.WriteFile(key, []byte("test fixture"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	cfg := BridgeConfig{PublicPool: true, Network: "testnet", EscrowKeyFile: key, VerifierSHA256: strings.Repeat("a", 64)}
	if err := cfg.validateHardenedRuntime(); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("expected the guard for a broadly readable key, got %v", err)
	}
	if err := os.Chmod(key, 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.validateHardenedRuntime(); err != nil {
		t.Fatal(err)
	}
	cfg.PayoutMinimumSompi = 1
	if err := cfg.validateHardenedRuntime(); err == nil || !strings.Contains(err.Error(), "separate payout planner") {
		t.Fatalf("expected the guard for running payments in the bridge, got %v", err)
	}
	cfg.PayoutMinimumSompi = 0
	cfg.VerifierSHA256 = ""
	if err := cfg.validateHardenedRuntime(); err == nil || !strings.Contains(err.Error(), "verifier_sha256") {
		t.Fatalf("expected a verifier pin requirement, got %v", err)
	}
}
