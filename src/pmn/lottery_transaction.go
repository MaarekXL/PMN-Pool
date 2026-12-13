package pmn

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/kaspanet/go-secp256k1"
	"github.com/kaspanet/kaspad/domain/consensus/model/externalapi"
	"github.com/kaspanet/kaspad/domain/consensus/utils/consensushashing"
	"github.com/kaspanet/kaspad/domain/consensus/utils/constants"
	"github.com/kaspanet/kaspad/domain/consensus/utils/hashes"
	"github.com/kaspanet/kaspad/domain/consensus/utils/subnetworks"
	"github.com/kaspanet/kaspad/domain/consensus/utils/txscript"
	"github.com/kaspanet/kaspad/domain/consensus/utils/utxo"
	"github.com/kaspanet/kaspad/util"
	"github.com/kaspanet/kaspad/util/bech32"
	"github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
)

const (
	lotteryNetworkFee     = 30_000_000
	maxLotteryStorageMass = 100_000
	lotteryStorageC       = 1_000_000_000_000
	// At this value the jackpot output consumes at most half the mass
	// budget, even before accounting for the storage removed by inputs.
	minLotteryOutput = 2 * lotteryStorageC / maxLotteryStorageMass
	maxLotteryValue  = constants.MaxSompi
	maxLotteryInputs = 64
)

type LotteryInput struct {
	TxID   string `json:"txid"`
	Index  uint32 `json:"index"`
	Amount uint64 `json:"amount_sompi,string"`
}

type LotterySignedTransfer struct {
	Inputs      []LotteryInput            `json:"inputs"`
	Transaction *keryxwire.RpcTransaction `json:"transaction"`
}

func parseLotteryAmount(value string) (uint64, error) {
	return strconv.ParseUint(value, 10, 64)
}

// SignLotteryTransfer runs offline. The source must use the pool's native
// Schnorr P2PK key. The destination can use any standard Keryx address.
func SignLotteryTransfer(plan LotteryTransfer, inputs []LotteryInput, secret []byte) (LotterySignedTransfer, error) {
	wire, domain, err := buildLotteryTransaction(plan, inputs)
	if err != nil {
		return LotterySignedTransfer{}, err
	}
	key, err := secp256k1.DeserializeSchnorrPrivateKeyFromSlice(secret)
	if err != nil {
		return LotterySignedTransfer{}, errors.New("invalid pool Schnorr key")
	}
	cache := &consensushashing.SighashReusedValues{}
	for i, input := range wire.Inputs {
		signature, err := txscript.RawTxInSignature(domain, i, consensushashing.SigHashAll, key, cache)
		if err != nil {
			return LotterySignedTransfer{}, err
		}
		input.SignatureScript = hex.EncodeToString(append([]byte{txscript.OpData65}, signature...))
	}
	signed := LotterySignedTransfer{Inputs: inputs, Transaction: wire}
	if _, err := validateLotteryTransaction(plan, signed); err != nil {
		return LotterySignedTransfer{}, err
	}
	return signed, nil
}

func validateLotteryTransaction(plan LotteryTransfer, signed LotterySignedTransfer) (string, error) {
	expected, domain, err := buildLotteryTransaction(plan, signed.Inputs)
	if err != nil {
		return "", err
	}
	wire := signed.Transaction
	if wire == nil || wire.Version != 0 || wire.LockTime != 0 || wire.Gas != 0 ||
		wire.Payload != "" || wire.VerboseData != nil || wire.SubnetworkId != expected.SubnetworkId ||
		wire.Mass != expected.Mass || len(wire.Inputs) != len(expected.Inputs) || len(wire.Outputs) != len(expected.Outputs) {
		return "", errors.New("unexpected fields in signed lottery transaction")
	}
	for i, out := range wire.Outputs {
		want := expected.Outputs[i]
		if out == nil || out.VerboseData != nil || out.Amount != want.Amount || !sameLotteryScript(want.ScriptPublicKey, out.ScriptPublicKey) {
			return "", errors.New("unexpected lottery output or pool change")
		}
	}
	cache := &consensushashing.SighashReusedValues{}
	for i, input := range wire.Inputs {
		if input == nil || input.VerboseData != nil || !sameLotteryOutpoint(expected.Inputs[i].PreviousOutpoint, input.PreviousOutpoint) ||
			input.Sequence != expected.Inputs[i].Sequence || input.SigOpCount != expected.Inputs[i].SigOpCount {
			return "", errors.New("unexpected lottery funding input")
		}
		if len(input.SignatureScript) != 132 {
			return "", errors.New("invalid lottery signature format")
		}
		signature, err := hex.DecodeString(input.SignatureScript)
		if err != nil || hex.EncodeToString(signature) != input.SignatureScript ||
			signature[0] != txscript.OpData65 || signature[len(signature)-1] != byte(consensushashing.SigHashAll) {
			return "", errors.New("invalid lottery signature format")
		}
		domain.Inputs[i].SignatureScript = signature
		poolScript := domain.Inputs[i].UTXOEntry.ScriptPublicKey()
		engine, err := txscript.NewEngine(poolScript, domain, i, 0, nil, nil, cache)
		if err != nil {
			return "", err
		}
		if err := engine.Execute(); err != nil {
			return "", fmt.Errorf("lottery input %d is not signed by the pool key: %w", i, err)
		}
	}
	return consensushashing.TransactionID(domain).String(), nil
}

func buildLotteryTransaction(plan LotteryTransfer, inputs []LotteryInput) (*keryxwire.RpcTransaction, *externalapi.DomainTransaction, error) {
	if (plan.Kind == "burn") != (plan.Destination == lotteryBurnAddress(plan.Network)) ||
		(plan.Kind == "prize") != (plan.Source != "") {
		return nil, nil, errors.New("lottery transaction source or burn destination does not match the plan type")
	}
	if err := validateLotteryAddresses(plan.Network, plan.spendingAddress(), plan.Destination); err != nil {
		return nil, nil, err
	}
	if plan.Amount < minLotteryOutput || plan.Amount > maxLotteryValue || len(inputs) == 0 || len(inputs) > maxLotteryInputs {
		return nil, nil, errors.New("lottery transaction requires at least 0.2 KRX and 1 to 64 funding inputs")
	}
	poolScript, _ := lotteryAddressScript(plan.Network, plan.spendingAddress(), true)
	destination, _ := lotteryAddressScript(plan.Network, plan.Destination, false)
	domain := &externalapi.DomainTransaction{SubnetworkID: subnetworks.SubnetworkIDNative}
	wire := &keryxwire.RpcTransaction{SubnetworkId: subnetworks.SubnetworkIDNative.String()}
	seen := make(map[externalapi.DomainOutpoint]bool, len(inputs))
	var total uint64
	for _, input := range inputs {
		id, err := externalapi.NewDomainTransactionIDFromString(input.TxID)
		if err != nil || id.String() != input.TxID || input.Amount == 0 || input.Amount > maxLotteryValue-total {
			return nil, nil, errors.New("invalid lottery funding outpoint or amount")
		}
		outpoint := externalapi.DomainOutpoint{TransactionID: *id, Index: input.Index}
		if seen[outpoint] {
			return nil, nil, errors.New("duplicate lottery funding outpoint")
		}
		seen[outpoint] = true
		total += input.Amount
		domain.Inputs = append(domain.Inputs, &externalapi.DomainTransactionInput{
			PreviousOutpoint: outpoint, Sequence: ^uint64(0), SigOpCount: 1,
			UTXOEntry: utxo.NewUTXOEntry(input.Amount, domainLotteryScript(poolScript), false, 0),
		})
		wire.Inputs = append(wire.Inputs, &keryxwire.RpcTransactionInput{
			PreviousOutpoint: &keryxwire.RpcOutpoint{TransactionId: input.TxID, Index: input.Index}, Sequence: ^uint64(0), SigOpCount: 1,
		})
	}
	if total < plan.Amount+lotteryNetworkFee {
		return nil, nil, errors.New("lottery funding must cover the full contribution and the 0.3 KRX network fee")
	}
	wire.Outputs = append(wire.Outputs, &keryxwire.RpcTransactionOutput{Amount: plan.Amount, ScriptPublicKey: destination})
	change := total - plan.Amount - lotteryNetworkFee
	if change != 0 {
		// v1.6.9-PoM treats a Schnorr output below 3 * (18 + 34 + 148)
		// sompi as dust at the default relay rate.
		if change < 600 {
			return nil, nil, errors.New("lottery pool change is below the Keryx dust threshold")
		}
		wire.Outputs = append(wire.Outputs, &keryxwire.RpcTransactionOutput{Amount: change, ScriptPublicKey: poolScript})
	}
	for _, out := range wire.Outputs {
		domain.Outputs = append(domain.Outputs, &externalapi.DomainTransactionOutput{Value: out.Amount, ScriptPublicKey: domainLotteryScript(out.ScriptPublicKey)})
	}
	wire.Mass = lotteryStorageMass(inputs, wire.Outputs, total)
	if wire.Mass > maxLotteryStorageMass {
		return nil, nil, errors.New("lottery transaction exceeds the Keryx standard storage mass limit; select different inputs")
	}
	return wire, domain, nil
}

// KIP-0009 contextual mass for standard scripts, which occupy one storage cell each.
func lotteryStorageMass(inputs []LotteryInput, outputs []*keryxwire.RpcTransactionOutput, total uint64) uint64 {
	var harmonicOutputs, inputMass uint64
	for _, output := range outputs {
		harmonicOutputs += lotteryStorageC / output.Amount
	}
	if len(outputs) == 1 || len(inputs) <= 2 {
		for _, input := range inputs {
			inputMass += lotteryStorageC / input.Amount
		}
	} else {
		count := uint64(len(inputs))
		inputMass = count * (lotteryStorageC / (total / count))
	}
	return harmonicOutputs - min(harmonicOutputs, inputMass)
}

func domainLotteryScript(script *keryxwire.RpcScriptPublicKey) *externalapi.ScriptPublicKey {
	decoded, _ := hex.DecodeString(script.ScriptPublicKey)
	return &externalapi.ScriptPublicKey{Version: uint16(script.Version), Script: decoded}
}

func validateLotteryAddresses(network, pool, destination string) error {
	if pool == destination {
		return errors.New("lottery destination must be a separate wallet address")
	}
	if _, err := lotteryAddressScript(network, pool, true); err != nil {
		return fmt.Errorf("pool address: %w", err)
	}
	if _, err := lotteryAddressScript(network, destination, false); err != nil {
		return fmt.Errorf("lottery address: %w", err)
	}
	return nil
}

func (plan LotteryTransfer) spendingAddress() string {
	if plan.Source != "" {
		return plan.Source
	}
	return plan.Pool
}

// The official Keryx v1.6.9-PoM consensus uses this domain-separated hash
// as its hash-derived burn public key. Network prefixes change the address
// encoding while preserving the underlying consensus output script.
func lotteryBurnAddress(network string) string {
	prefix := lotteryAddressPrefix(network)
	if prefix == "" {
		return ""
	}
	writer := hashes.NewTransactionHashWriter()
	writer.InfallibleWrite([]byte("KERYX_PROOF_OF_BURN_V1"))
	return bech32.Encode(prefix, writer.Finalize().ByteSlice(), 0)
}

func lotteryAddressPrefix(network string) string {
	switch network {
	case "testnet":
		return "keryxtest"
	case "mainnet":
		return "keryx"
	default:
		return ""
	}
}

func lotteryAddressScript(network, address string, schnorrOnly bool) (*keryxwire.RpcScriptPublicKey, error) {
	wantPrefix := lotteryAddressPrefix(network)
	if wantPrefix == "" {
		return nil, errors.New("unknown Keryx network")
	}
	if len(address) > 80 {
		return nil, errors.New("invalid Keryx address")
	}
	prefix, data, version, err := bech32.Decode(address)
	if err != nil || prefix != wantPrefix || bech32.Encode(prefix, data, version) != address {
		return nil, errors.New("invalid Keryx address for the selected network")
	}
	if schnorrOnly && version != 0 {
		return nil, errors.New("offline signer requires a Schnorr P2PK address")
	}
	// The encoding prefix selects the network. The output script uses only
	// the address version and payload.
	var addr util.Address
	switch version {
	case 0:
		addr, err = util.NewAddressPublicKey(data, util.Bech32PrefixKaspa)
	case 1:
		addr, err = util.NewAddressPublicKeyECDSA(data, util.Bech32PrefixKaspa)
	case 8:
		addr, err = util.NewAddressScriptHashFromHash(data, util.Bech32PrefixKaspa)
	default:
		return nil, errors.New("unsupported Keryx address version")
	}
	if err != nil {
		return nil, err
	}
	spk, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, err
	}
	return &keryxwire.RpcScriptPublicKey{Version: uint32(spk.Version), ScriptPublicKey: hex.EncodeToString(spk.Script)}, nil
}

func lotteryConfirmationDepth(want, reported string) (uint64, error) {
	name := strings.ToLower(reported)
	switch {
	case want == "testnet" && name == "keryx-testnet-10":
		return 6_000, nil
	case want == "mainnet" && name == "keryx-mainnet":
		return 432_000, nil
	default:
		return 0, fmt.Errorf("lottery ledger %s does not match supported Keryx network %q", want, reported)
	}
}
