package keryxstratum

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/google/uuid"
	"github.com/kaspanet/kaspad/util/bech32"
	"github.com/keryx-labs/keryx-stratum-bridge/src/gostratum"
)

var workerNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func loopbackAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (cfg BridgeConfig) validate() error {
	if cfg.Network != "mainnet" && cfg.Network != "testnet" {
		return fmt.Errorf("network must be mainnet or testnet")
	}
	if cfg.PayoutAddress == "" || cfg.EscrowKeyFile == "" || cfg.EscrowCert == "" || cfg.VerifierBinary == "" {
		return fmt.Errorf("payout_address, escrow_key_file, escrow_cert and verifier_binary are required")
	}
	if cfg.PublicPool && !validPayoutAddress(cfg.PayoutAddress, cfg.Network) {
		return fmt.Errorf("payout_address must be a valid KRX address on the configured network")
	}
	if cfg.PublicPool && cfg.PoolShareDiff != 0 {
		target := DiffToTarget(cfg.PoolShareDiff)
		if target.Sign() <= 0 || target.BitLen() > 256 {
			return fmt.Errorf("invalid pool_share_difficulty")
		}
	}
	if cfg.HardenedRuntime {
		if err := cfg.validateHardenedRuntime(); err != nil {
			return err
		}
	}
	if !cfg.PublicPool && cfg.PayoutMinimumSompi > 0 {
		return fmt.Errorf("payout_minimum_sompi requires public_pool")
	}
	if cfg.DatabaseDiskPath != "" || cfg.DatabaseMinFreeGiB != 0 {
		if !cfg.PublicPool || runtime.GOOS != "linux" || !filepath.IsAbs(cfg.DatabaseDiskPath) ||
			cfg.DatabaseMinFreeGiB == 0 || uint64(cfg.DatabaseMinFreeGiB) > math.MaxUint64>>31 {
			return fmt.Errorf("disk protection requires a Linux public pool, an absolute database_disk_path and a valid database_min_free_gib")
		}
	}
	if !cfg.PublicPool && cfg.WorkerAuthFile == "" {
		return fmt.Errorf("worker_auth_file is required in private mode")
	}
	if cfg.BlockTaskActivationDAA != 0 {
		return fmt.Errorf("block_task_activation_daa must be zero: block tasks are unscheduled on the pinned H15/H16 networks")
	}
	if !loopbackAddress(cfg.RPCServer) {
		return fmt.Errorf("keryxd_address must use loopback; protect remote RPC with a local authenticated tunnel")
	}
	if cfg.HealthCheckPort != "" && !loopbackAddress(cfg.HealthCheckPort) {
		return fmt.Errorf("health_check_port must use loopback")
	}
	if cfg.PromPort != "" && !loopbackAddress(cfg.PromPort) {
		return fmt.Errorf("prom_port must use loopback")
	}
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return fmt.Errorf("tls_cert_file and tls_key_file must be set together")
	}
	if !loopbackAddress(cfg.StratumPort) && cfg.TLSCertFile == "" {
		return fmt.Errorf("a non-loopback Stratum listener requires TLS")
	}
	if math.IsNaN(cfg.MinHoldingKRX) || math.IsInf(cfg.MinHoldingKRX, 0) || cfg.MinHoldingKRX < 0 || cfg.MinHoldingKRX > float64(math.MaxUint64)/1e8 {
		return fmt.Errorf("invalid min_holding_krx")
	}
	if cfg.MaxConnections < 0 || cfg.MaxConnections > 1024 {
		return fmt.Errorf("max_connections must be within 0..1024")
	}
	if cfg.MaxConnectionsPerIP < 0 || cfg.MaxConnectionsPerIP > 1024 {
		return fmt.Errorf("max_connections_per_ip must be within 0..1024")
	}
	return nil
}

func loadWorkerAuth(path string) (map[string][32]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read worker_auth_file")
	}
	if len(data) > 32768 {
		return nil, fmt.Errorf("worker auth file exceeds size limit")
	}
	var encoded map[string]string
	if json.Unmarshal(data, &encoded) != nil || len(encoded) == 0 || len(encoded) > 128 {
		return nil, fmt.Errorf("worker_auth_file must map 1..128 worker names to SHA256 token digests")
	}
	auth := make(map[string][32]byte)
	for name, digest := range encoded {
		b, err := hex.DecodeString(digest)
		if !workerNamePattern.MatchString(name) || err != nil || len(b) != 32 {
			return nil, fmt.Errorf("invalid worker name or token digest")
		}
		var hash [32]byte
		copy(hash[:], b)
		auth[name] = hash
	}
	return auth, nil
}

func secureAuthorize(cfg BridgeConfig, auth map[string][32]byte) gostratum.EventHandler {
	return func(ctx *gostratum.StratumContext, event gostratum.JsonRpcEvent) error {
		if ctx.IsAuthorized() || len(event.Params) != 2 || !ctx.StratumV3 {
			return relayError(ctx, event, 24, "subscribe using keryx-stratum-v3 before authorization")
		}
		login, ok := event.Params[0].(string)
		if !ok {
			return relayError(ctx, event, 24, "invalid worker credentials")
		}
		token, ok := event.Params[1].(string)
		if !ok || len(token) < 32 || len(token) > 256 {
			return relayError(ctx, event, 24, "invalid worker credentials")
		}
		parts := strings.Split(login, ".")
		if len(parts) != 2 || parts[0] != cfg.PayoutAddress || !workerNamePattern.MatchString(parts[1]) {
			return relayError(ctx, event, 24, "configured payout and worker name required")
		}
		expected, exists := auth[parts[1]]
		actual := sha256.Sum256([]byte(token))
		if !exists || subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
			return relayError(ctx, event, 24, "invalid worker credentials")
		}
		ip := net.ParseIP(ctx.RemoteAddr)
		if !ctx.Secure && (ip == nil || !ip.IsLoopback()) {
			return relayError(ctx, event, 24, "TLS required")
		}
		return gostratum.HandleAuthorize(ctx, event)
	}
}

func publicAuthorize(network string) gostratum.EventHandler {
	return func(ctx *gostratum.StratumContext, event gostratum.JsonRpcEvent) error {
		if ctx.IsAuthorized() || !ctx.StratumV3 || len(event.Params) != 2 {
			return relayError(ctx, event, 24, "subscribe using keryx-stratum-v3 before authorization")
		}
		if ip := net.ParseIP(ctx.RemoteAddr); !ctx.Secure && (ip == nil || !ip.IsLoopback()) {
			return relayError(ctx, event, 24, "TLS required")
		}
		login, ok := event.Params[0].(string)
		if !ok || len(login) > 144 {
			return relayError(ctx, event, 24, "invalid KRX login")
		}
		password, ok := event.Params[1].(string)
		if !ok || len(password) > 256 {
			return relayError(ctx, event, 24, "invalid Stratum password field")
		}
		address, worker, named := strings.Cut(login, ".")
		if !validPayoutAddress(address, network) || (named && !workerNamePattern.MatchString(worker)) {
			return relayError(ctx, event, 24, "use a valid KRX payout address with an optional worker name")
		}
		// A payout address is public. Audit ownership requires an independent
		// session identity or the same private rig token after reconnect.
		if len(password) >= 32 {
			digest := sha256.Sum256([]byte("PMN audit v1\x00" + network + "\x00" + login + "\x00" + password))
			ctx.AuditIdentity = hex.EncodeToString(digest[:])
		} else {
			ctx.AuditIdentity = uuid.NewString()
		}
		return gostratum.HandleAuthorize(ctx, event)
	}
}

func validPayoutAddress(address, network string) bool {
	wantPrefix := "keryx"
	if network == "testnet" {
		wantPrefix = "keryxtest"
	}
	hrp, encoded, ok := strings.Cut(address, ":")
	// The address body contains 33 or 34 data bytes and eight checksum symbols.
	if !ok || hrp != wantPrefix || (len(encoded) != 61 && len(encoded) != 63) || strings.Contains(encoded, ":") {
		return false
	}
	prefix, payload, version, err := bech32.Decode(address)
	if err != nil || bech32.Encode(prefix, payload, version) != address {
		return false
	}
	switch version {
	case 0, 8:
		return len(payload) == 32
	case 1:
		return len(payload) == 33
	default:
		return false
	}
}

func (cfg BridgeConfig) validateHardenedRuntime() error {
	if !cfg.PublicPool || cfg.PayoutMinimumSompi != 0 {
		return fmt.Errorf("hardened_runtime requires public_pool and a separate payout planner")
	}
	if cfg.Network == "mainnet" && cfg.MineWhenNotSynced {
		return fmt.Errorf("mine_when_not_synced is limited to test networks")
	}
	if digest, err := hex.DecodeString(cfg.VerifierSHA256); err != nil || len(digest) != sha256.Size || cfg.VerifierSHA256 != strings.ToLower(cfg.VerifierSHA256) {
		return fmt.Errorf("hardened_runtime requires verifier_sha256 as a lowercase SHA-256 digest")
	}
	for _, key := range []struct{ field, path string }{
		{"escrow_key_file", cfg.EscrowKeyFile}, {"tls_key_file", cfg.TLSKeyFile},
	} {
		if key.path == "" {
			continue
		}
		info, err := os.Stat(key.path)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%s must refer to a readable regular file", key.field)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("%s must be accessible only to its owner (0600 or stricter)", key.field)
		}
	}
	return nil
}
