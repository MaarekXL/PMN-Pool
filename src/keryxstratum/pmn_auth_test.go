package keryxstratum

import (
	"context"
	"testing"

	"github.com/keryx-labs/keryx-stratum-bridge/src/gostratum"
	"go.uber.org/zap"
)

func TestPMNPublicStratumLogins(t *testing.T) {
	const main = "keryx:qp0l70zd5x85ttwd6jv7g3s3a8llzj96d8dncn4zmhv4tlzx5k2jyfd94ujhy"
	const testnetA = "keryxtest:qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqsltrsz83"
	const testnetB = "keryxtest:qxaqrlzlf6wes72en3568khahq66wf27tuhfxn5nytkd8tcep2c0vrsrvha8p2d"
	sessions := make(map[string]string)
	for _, tc := range []struct {
		name, login, wallet string
		supr, remote        bool
	}{
		{"official miner", testnetA + ".rig01", testnetA, false, false},
		{"Supr compression offer", testnetB + ".rig01", testnetB, true, false},
		{"unnamed rig", testnetA, testnetA, false, false},
		{"wrong network", main + ".rig01", "", false, false},
		{"incorrect checksum", testnetA[:len(testnetA)-1] + "q.rig01", "", false, false},
		{"checksum-only body", "keryxtest:sltrsz83", "", false, false},
		{"invalid suffix", testnetA + ".rig.one", "", false, false},
		{"unencrypted remote session", testnetA + ".rig01", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, conn := gostratum.NewMockContext(context.Background(), zap.NewNop(), MiningStateGenerator())
			defer conn.Close()
			ctx.PublicPool = true
			if tc.remote {
				ctx.RemoteAddr = "192.0.2.3"
			}
			subscribe := []any{"keryx-miner/test", gostratum.StratumV3Capability}
			if tc.supr {
				subscribe = append(subscribe, "keryx.notify_encoding=zstd")
			}
			done := make(chan struct{})
			conn.AsyncReadTestDataFromBuffer(func([]byte) { close(done) })
			if err := gostratum.HandleSubscribe(ctx, gostratum.NewEvent("1", "mining.subscribe", subscribe)); err != nil || !ctx.StratumV3 {
				t.Fatalf("subscribe: %v", err)
			}
			<-done
			done = make(chan struct{})
			conn.AsyncReadTestDataFromBuffer(func([]byte) { close(done) })
			if err := publicAuthorize("testnet")(ctx, gostratum.NewEvent("2", "mining.authorize", []any{tc.login, "x"})); err != nil {
				t.Fatal(err)
			}
			<-done
			if ctx.IsAuthorized() != (tc.wallet != "") {
				t.Fatalf("authorized=%v for %q", ctx.IsAuthorized(), tc.login)
			}
			if tc.wallet != "" {
				if ctx.WalletAddr != tc.wallet || workerLogin(ctx) != tc.login {
					t.Fatalf("wallet=%q login=%q", ctx.WalletAddr, workerLogin(ctx))
				}
				sessions[tc.name] = workerKey(ctx)
			}
		})
	}
	if sessions["official miner"] == sessions["Supr compression offer"] {
		t.Fatal("two wallets using rig01 share a service identity")
	}
}

func TestPMNPrivateAuditIdentityOnReconnect(t *testing.T) {
	const login = "keryxtest:qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqsltrsz83.rig01"
	open := func(password string) string {
		t.Helper()
		ctx, conn := gostratum.NewMockContext(context.Background(), zap.NewNop(), MiningStateGenerator())
		defer conn.Close()
		ctx.PublicPool, ctx.StratumV3 = true, true
		conn.AsyncReadTestDataFromBuffer(func([]byte) {})
		if err := publicAuthorize("testnet")(ctx, gostratum.NewEvent("1", "mining.authorize", []any{login, password})); err != nil {
			t.Fatal(err)
		}
		if !ctx.IsAuthorized() || workerKey(ctx) == "" {
			t.Fatal("valid payout login did not receive an audit identity")
		}
		return workerKey(ctx)
	}
	const token = "fixture-value-for-the-original-rig-only"
	stable := open(token)
	if stable != open(token) || stable == open(token+"-other") || stable == open("x") || open("x") == open("x") {
		t.Fatal("audit identities did not distinguish sessions and resumable rigs")
	}
}
