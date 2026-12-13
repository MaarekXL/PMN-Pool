package gostratum

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/mattn/go-colorable"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type StratumMethod string

const (
	StratumMethodSubscribe StratumMethod = "mining.subscribe"
	StratumMethodAuthorize StratumMethod = "mining.authorize"
	StratumMethodSubmit    StratumMethod = "mining.submit"
	StratumMethodKeepalive StratumMethod = "mining.keepalive"
)

// StratumV3Capability is the mining.subscribe second parameter sent by keryx-miner
// v0.5.4+ to negotiate the v3 protocol (notify with bits, PoM submit, keepalive).
const StratumV3Capability = "keryx-stratum-v3"

func DefaultLogger() *zap.Logger {
	cfg := zap.NewDevelopmentEncoderConfig()
	cfg.EncodeLevel = zapcore.CapitalColorLevelEncoder
	return zap.New(zapcore.NewCore(
		zapcore.NewConsoleEncoder(cfg),
		zapcore.AddSync(colorable.NewColorableStdout()),
		zapcore.DebugLevel,
	))
}

func DefaultConfig(logger *zap.Logger) StratumListenerConfig {
	return StratumListenerConfig{
		StateGenerator: func() any { return nil },
		HandlerMap:     DefaultHandlers(),
		Port:           ":5555",
		Logger:         logger,
	}
}

func DefaultHandlers() StratumHandlerMap {
	return StratumHandlerMap{
		string(StratumMethodSubscribe): HandleSubscribe,
		string(StratumMethodAuthorize): HandleAuthorize,
		string(StratumMethodSubmit):    HandleSubmit,
		string(StratumMethodKeepalive): HandleKeepalive,
	}
}

// HandleKeepalive acknowledges a mining.keepalive. The miner treats a missing or
// non-true reply as a dead connection and reconnects, so always answer true.
func HandleKeepalive(ctx *StratumContext, event JsonRpcEvent) error {
	return ctx.Reply(NewResponse(event, true, nil))
}

func HandleAuthorize(ctx *StratumContext, event JsonRpcEvent) error {
	if ctx.IsAuthorized() {
		return ctx.Reply(NewResponse(event, nil, []any{24, "already authorized", nil}))
	}
	if len(event.Params) < 1 {
		return fmt.Errorf("malformed event from miner, expected param[1] to be address")
	}
	address, ok := event.Params[0].(string)
	if !ok {
		return fmt.Errorf("malformed event from miner, expected param[1] to be address string")
	}
	parts := strings.Split(address, ".")
	var workerName string
	if len(parts) >= 2 {
		address = parts[0]
		workerName = parts[1]
	}
	var err error
	address, err = CleanWallet(address)
	if err != nil {
		return fmt.Errorf("invalid wallet format %s: %w", address, err)
	}

	ctx.WalletAddr = address
	ctx.WorkerName = workerName
	ctx.Logger = ctx.Logger.With(zap.String("worker", ctx.WorkerName), zap.String("addr", ctx.WalletAddr))
	ctx.MarkAuthorized()

	if err := ctx.Reply(NewResponse(event, true, nil)); err != nil {
		return errors.Wrap(err, "failed to send response to authorize")
	}
	if ctx.Extranonce != "" {
		SendExtranonce(ctx)
	}

	ctx.Logger.Info(fmt.Sprintf("client authorized, address: %s", ctx.WalletAddr))
	return nil
}

func HandleSubscribe(ctx *StratumContext, event JsonRpcEvent) error {
	if ctx.IsAuthorized() {
		return ctx.Reply(NewResponse(event, nil, []any{24, "subscribe before authorize", nil}))
	}
	// PMN serves the ordinary uncompressed format when Supr advertises zstd.
	if ctx.PublicPool && len(event.Params) == 3 && event.Params[2] == "keryx.notify_encoding=zstd" {
		event.Params = event.Params[:2]
	}
	if len(event.Params) > 2 {
		return ctx.Reply(NewResponse(event, nil, []any{20, "invalid subscribe parameters", nil}))
	}
	if len(event.Params) > 0 {
		app, ok := event.Params[0].(string)
		if !ok || len(app) > 128 {
			return ctx.Reply(NewResponse(event, nil, []any{20, "invalid application name", nil}))
		}
		for _, c := range app {
			if c < 32 || c > 126 {
				return ctx.Reply(NewResponse(event, nil, []any{20, "invalid application name", nil}))
			}
		}
	}
	if err := ctx.Reply(NewResponse(event,
		[]any{true, "EthereumStratum/1.0.0"}, nil)); err != nil {
		return errors.Wrap(err, "failed to send response to subscribe")
	}
	if len(event.Params) > 0 {
		app, ok := event.Params[0].(string)
		if ok {
			ctx.RemoteApp = app
		}
	}
	if len(event.Params) > 1 {
		if capability, ok := event.Params[1].(string); ok && capability == StratumV3Capability {
			ctx.StratumV3 = true
		}
	}

	ctx.Logger.Info("client subscribed ", zap.Any("context", ctx))
	return nil
}

func HandleSubmit(ctx *StratumContext, event JsonRpcEvent) error {
	// stub
	ctx.Logger.Info("work submission")
	return nil
}

func SendExtranonce(ctx *StratumContext) {
	if err := ctx.Send(NewEvent("", "set_extranonce", []any{ctx.Extranonce})); err != nil {
		// should we doing anything further on failure
		ctx.Logger.Error(errors.Wrap(err, "failed to set extranonce").Error(), zap.Any("context", ctx))
	}
}

var walletRegex = regexp.MustCompile("^(keryx|keryxtest):[a-z0-9]+$")

func CleanWallet(in string) (string, error) {
	if !strings.HasPrefix(in, "keryx:") && !strings.HasPrefix(in, "keryxtest:") {
		return CleanWallet("keryx:" + in)
	}
	if match := walletRegex.FindString(in); match != "" {
		return match, nil
	}
	return "", errors.New("unable to coerce wallet to valid keryx address")
}
