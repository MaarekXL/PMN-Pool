package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc"
	"github.com/keryx-labs/keryx-stratum-bridge/src/pmn"
)

func runLotteryCommand(command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	network := flags.String("network", "testnet", "mainnet or testnet")
	pool := flags.String("pool", "", "PMN pool payout address")
	var address, source, idFlag, planFile, inputFile, keyFile, signedFile, rpcAddress, drawAt string
	var maximum uint64
	if command != "lottery-sign" && command != "lottery-time" && command != "lottery-reserve" {
		flags.StringVar(&idFlag, "id", "", "stable transfer UUID, reused on retries")
	}
	switch command {
	case "lottery-plan":
		flags.StringVar(&address, "address", "", "lottery wallet address")
		flags.Uint64Var(&maximum, "max-sompi", 0, "upper limit for the planned amount in sompi (0 uses the Keryx transaction limit)")
	case "lottery-burn-plan":
		flags.Uint64Var(&maximum, "max-sompi", 0, "upper limit for the overflow burn in sompi")
	case "lottery-prize-plan":
		flags.StringVar(&address, "address", "", "verified winning Keryx wallet address")
		flags.StringVar(&drawAt, "draw-at", "", "scheduled draw timestamp in RFC3339")
	case "lottery-time":
		flags.StringVar(&address, "wallet", "", "miner payout wallet")
	case "lottery-sign":
		flags.StringVar(&address, "address", "", "independently verified transfer destination")
		flags.StringVar(&source, "source", "", "independently verified reserve wallet for a prize payment")
		flags.StringVar(&planFile, "plan-file", "", "lottery-plan JSON file")
		flags.StringVar(&inputFile, "inputs-file", "", "JSON array of selected pool funding outpoints")
		flags.StringVar(&keyFile, "key-file", "", "private offline file containing the raw 32-byte source-wallet Schnorr key in hexadecimal")
	case "lottery-stage":
		flags.StringVar(&signedFile, "signed-file", "", "lottery-sign JSON file")
	case "lottery-send":
		flags.StringVar(&rpcAddress, "rpc", "", "local Keryx gRPC endpoint as loopback IP:port")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || (*network != "mainnet" && *network != "testnet") || *pool == "" {
		return errors.New("provide -network and -pool, with no positional arguments")
	}
	if command == "lottery-sign" {
		signed, err := signLotteryOffline(*network, *pool, source, address, planFile, inputFile, keyFile)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(signed)
	}
	var id uuid.UUID
	if command != "lottery-time" && command != "lottery-reserve" {
		var err error
		id, err = uuid.Parse(idFlag)
		if err != nil || id == uuid.Nil || id.String() != idFlag {
			return errors.New("provide a canonical nonzero -id UUID and save it before retrying")
		}
	}
	if command == "lottery-send" {
		host, port, err := net.SplitHostPort(rpcAddress)
		number, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || portErr != nil || number == 0 || !net.ParseIP(host).IsLoopback() {
			return errors.New("lottery-send requires a numeric loopback Keryx gRPC endpoint")
		}
	}
	dsn := os.Getenv("PMN_DATABASE_URL")
	if dsn == "" {
		return errors.New("PMN_DATABASE_URL is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	ledger, err := pmn.OpenExisting(ctx, dsn, *network, *pool)
	if err != nil {
		return err
	}
	defer ledger.Close()
	var result any
	switch command {
	case "lottery-plan":
		result, err = ledger.PlanLotteryTransfer(ctx, id, address, maximum)
	case "lottery-burn-plan":
		result, err = ledger.PlanLotteryBurn(ctx, id, maximum)
	case "lottery-prize-plan":
		when, parseErr := time.Parse(time.RFC3339, drawAt)
		if parseErr != nil {
			return errors.New("provide the scheduled -draw-at timestamp in RFC3339")
		}
		result, err = ledger.PlanLotteryPrize(ctx, id, address, when)
	case "lottery-time":
		result, err = ledger.WalletMiningTime(ctx, address)
	case "lottery-reserve":
		result, err = ledger.LotteryReserveStatus(ctx)
	case "lottery-stage":
		var signed pmn.LotterySignedTransfer
		if err := readLotteryJSON(signedFile, &signed); err != nil {
			return err
		}
		result, err = ledger.StageLotteryTransfer(ctx, id, signed)
	case "lottery-status":
		result, err = ledger.LotteryTransferStatus(ctx, id)
	case "lottery-send":
		node := keryxrpc.NewClient(rpcAddress)
		defer node.Close()
		result, err = ledger.SendLotteryTransfer(ctx, id, node)
	}
	if err != nil {
		if command == "lottery-time" || command == "lottery-reserve" {
			return err
		}
		return fmt.Errorf("lottery transfer %s: %w", id, err)
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func signLotteryOffline(network, pool, source, address, planFile, inputFile, keyFile string) (pmn.LotterySignedTransfer, error) {
	var plan pmn.LotteryTransfer
	if err := readLotteryJSON(planFile, &plan); err != nil {
		return pmn.LotterySignedTransfer{}, err
	}
	if plan.Network != network || plan.Pool != pool || plan.Source != source || plan.Destination != address || plan.Status != "planned" || plan.TxID != "" {
		return pmn.LotterySignedTransfer{}, errors.New("plan must be unsigned and match the expected network and both wallet addresses")
	}
	var inputs []pmn.LotteryInput
	if err := readLotteryJSON(inputFile, &inputs); err != nil {
		return pmn.LotterySignedTransfer{}, err
	}
	file, err := os.Open(keyFile)
	if err != nil {
		return pmn.LotterySignedTransfer{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 128 {
		return pmn.LotterySignedTransfer{}, errors.New("use a regular offline key file with owner-only permissions (0600 or stricter)")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 129))
	if err != nil {
		return pmn.LotterySignedTransfer{}, err
	}
	defer clear(raw)
	var key [32]byte
	defer clear(key[:])
	encoded := bytes.TrimSpace(raw)
	if len(encoded) != hex.EncodedLen(len(key)) {
		return pmn.LotterySignedTransfer{}, errors.New("offline key file must contain one 32-byte hexadecimal private key")
	}
	if _, err := hex.Decode(key[:], encoded); err != nil {
		return pmn.LotterySignedTransfer{}, errors.New("offline key file is not valid hexadecimal")
	}
	return pmn.SignLotteryTransfer(plan, inputs, key[:])
}

func readLotteryJSON(path string, value any) error {
	const maxSize = 64 * 1024
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	if err != nil {
		return err
	}
	if len(data) > maxSize {
		return fmt.Errorf("lottery JSON file exceeds %d bytes", maxSize)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errors.New("lottery JSON file must contain exactly one value")
	}
	return nil
}
