package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"math/big"
	"os"
	"time"

	"github.com/keryx-labs/keryx-stratum-bridge/src/pmn"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	command := os.Args[1]
	switch command {
	case "lottery-plan", "lottery-burn-plan", "lottery-prize-plan", "lottery-reserve", "lottery-time", "lottery-sign", "lottery-stage", "lottery-status", "lottery-send":
		if err := runLotteryCommand(command, os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	switch command {
	case "plan", "credit-confirmed", "init-schema", "init-retention", "retain-shares", "finalize-block":
	default:
		usage()
	}
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	network := flags.String("network", "testnet", "mainnet or testnet")
	pool := flags.String("pool", "", "PMN pool payout address from the bridge configuration")
	requireExisting := command == "retain-shares" || command == "finalize-block"
	if command == "plan" || command == "credit-confirmed" {
		flags.BoolVar(&requireExisting, "require-existing-schema", false, "use provisioned schema without database DDL")
	}
	var minimum, amount, output *uint64
	var summary, dryRun *bool
	var block, txid, window, outcome *string
	switch command {
	case "plan":
		minimum = flags.Uint64("minimum-sompi", 0, "minimum eligible wallet balance in sompi")
		summary = flags.Bool("summary", false, "print only the cutoff, creation status and wallet count")
	case "credit-confirmed":
		block = flags.String("block", "", "PMN candidate block hash (hex)")
		txid = flags.String("txid", "", "confirmed eligible reward transaction ID (hex)")
		output = flags.Uint64("output-index", 0, "confirmed reward output index")
		window = flags.String("window-work", "", "PPLNS window in weighted work units (defaults to the configured retention window)")
		amount = flags.Uint64("gross-mining-sompi", 0, "confirmed gross mining output in sompi, before the 10% lottery contribution")
	case "init-retention":
		window = flags.String("window-work", "", "fixed PPLNS window in weighted work units (testnet default: calibrate from six hours of shares)")
	case "retain-shares":
		dryRun = flags.Bool("dry-run", false, "evaluate the oldest partition without creating or purging partitions")
	case "finalize-block":
		block = flags.String("block", "", "PMN candidate block hash (hex)")
		outcome = flags.String("outcome", "", "credited after all eligible outputs, or orphaned after chain reconciliation")
	}
	_ = flags.Parse(os.Args[2:])
	if command == "credit-confirmed" {
		given := false
		flags.Visit(func(f *flag.Flag) { given = given || f.Name == "output-index" })
		if !given {
			log.Fatal("provide -output-index for the confirmed reward")
		}
		if *amount == 0 {
			log.Fatal("provide a positive -gross-mining-sompi for the confirmed mining output")
		}
	}
	if flags.NArg() != 0 || (*network != "mainnet" && *network != "testnet") || (command != "init-schema" && *pool == "") {
		log.Fatal("provide -network and -pool, with no positional arguments")
	}
	dsn := os.Getenv("PMN_DATABASE_URL")
	if dsn == "" {
		log.Fatal("PMN_DATABASE_URL is required")
	}
	timeout := 30 * time.Second
	switch command {
	case "init-retention":
		timeout = 45 * time.Minute
	case "retain-shares":
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	open := pmn.Open
	if requireExisting {
		open = pmn.OpenExisting
	}
	ledger, err := open(ctx, dsn, *network, *pool)
	if err != nil {
		log.Fatal(err)
	}
	defer ledger.Close()
	var result any
	switch command {
	case "init-schema":
		result = map[string]bool{"initialized": true}
	case "init-retention":
		if *window == "" && *network == "testnet" {
			result, err = ledger.EnableTestnetRetention(ctx)
			break
		}
		units, ok := new(big.Int).SetString(*window, 10)
		if !ok {
			log.Fatal("provide a valid -window-work")
		}
		err = ledger.EnableRetention(ctx, units)
		result = map[string]bool{"retention_initialized": err == nil}
	case "retain-shares":
		result, err = ledger.MaintainShareRetention(ctx, *dryRun)
	case "finalize-block":
		err = ledger.FinalizeBlockAccounting(ctx, hash(*block), *outcome)
		result = map[string]bool{"finalized": err == nil}
	case "plan":
		var run pmn.PayoutRun
		run, err = ledger.PlanHourly(ctx, *minimum)
		result = run
		if *summary && err == nil {
			result = map[string]any{"cutoff_utc": run.Cutoff, "created": run.Created, "wallet_count": len(run.Items)}
		}
	case "credit-confirmed":
		var units *big.Int
		if *window != "" {
			var ok bool
			units, ok = new(big.Int).SetString(*window, 10)
			if !ok {
				log.Fatal("invalid window-work")
			}
		}
		if *output > math.MaxUint32 {
			log.Fatal("invalid output-index")
		}
		result, err = ledger.CreditConfirmedMiningReward(ctx, pmn.ConfirmedReward{
			BlockHash: hash(*block), TxID: hash(*txid), OutputIndex: uint32(*output), Window: units, Amount: *amount,
		})
	}
	if err != nil {
		log.Fatal(err)
	}
	if err = json.NewEncoder(os.Stdout).Encode(result); err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: pmn-payments <command> [flags]")
	fmt.Fprintln(os.Stderr, "Commands: plan, credit-confirmed, init-schema, init-retention, retain-shares, finalize-block")
	fmt.Fprintln(os.Stderr, "Lottery: lottery-plan, lottery-burn-plan, lottery-prize-plan, lottery-reserve, lottery-time, lottery-sign, lottery-stage, lottery-status, lottery-send")
	os.Exit(2)
}

func hash(value string) [32]byte {
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != 32 {
		log.Fatal("expected a 32-byte hexadecimal hash")
	}
	return [32]byte(decoded)
}
