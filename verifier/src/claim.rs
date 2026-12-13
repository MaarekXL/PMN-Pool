//! Escrow claim transactions, built and signed with the node's own script and sighash code.
use keryx_consensus_core::{
    hashing::{
        sighash::{SigHashReusedValuesUnsync, calc_schnorr_signature_hash},
        sighash_type::SIG_HASH_ALL,
    },
    subnets::SUBNETWORK_ID_NATIVE,
    tx::{
        PopulatedTransaction, ScriptPublicKey, Transaction, TransactionId, TransactionInput,
        TransactionOutpoint, TransactionOutput, UtxoEntry,
    },
};
use keryx_txscript::{
    opcodes::codes::{OpCheckSequenceVerify, OpCheckSig},
    script_builder::ScriptBuilder,
};
use secp256k1::{Keypair, Message, SECP256K1};
use serde::Deserialize;

/// Flat fee of one claim transaction, as paid by the official miner.
pub const CLAIM_FEE_SOMPI: u64 = 30_000_000;
/// Most escrow outputs one claim transaction spends.
pub const MAX_CLAIM_INPUTS: usize = 87;

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ClaimInput {
    pub txid: String,
    pub index: u32,
    pub amount: u64,
    pub daa: u64,
}

/// The coinbase escrow script the node builds for `pubkey` under a `csv`-block lock.
pub fn escrow_script(pubkey: &[u8; 32], csv: u64) -> Result<ScriptPublicKey, String> {
    let script = ScriptBuilder::new()
        .add_sequence(csv)
        .and_then(|b| b.add_op(OpCheckSequenceVerify))
        .and_then(|b| b.add_data(pubkey))
        .and_then(|b| b.add_op(OpCheckSig))
        .map_err(|_| "cannot build escrow script")?
        .drain();
    Ok(ScriptPublicKey::from_vec(0, script))
}

/// A transaction spending `inputs` (escrow outputs locked to `pair`) to `payout`, every
/// input signed; returns it with the UTXO entries it spends.
pub fn build(
    pair: &Keypair,
    payout: &ScriptPublicKey,
    inputs: &[ClaimInput],
    csv: u64,
) -> Result<(Transaction, Vec<UtxoEntry>), String> {
    if inputs.is_empty() || inputs.len() > MAX_CLAIM_INPUTS {
        return Err("claim input count out of range".into());
    }
    let pubkey = pair.x_only_public_key().0.serialize();
    let script = escrow_script(&pubkey, csv)?;
    let mut total = 0u64;
    let mut tx_inputs = Vec::with_capacity(inputs.len());
    let mut entries = Vec::with_capacity(inputs.len());
    for input in inputs {
        let txid: [u8; 32] = hex::decode(&input.txid)
            .map_err(|_| "invalid escrow txid")?
            .try_into()
            .map_err(|_| "invalid escrow txid")?;
        total = total
            .checked_add(input.amount)
            .ok_or("claim amount overflow")?;
        tx_inputs.push(TransactionInput::new(
            TransactionOutpoint::new(TransactionId::from_bytes(txid), input.index),
            vec![],
            csv,
            1,
        ));
        entries.push(UtxoEntry::new(
            input.amount,
            script.clone(),
            input.daa,
            true,
        ));
    }
    let amount = total
        .checked_sub(CLAIM_FEE_SOMPI)
        .filter(|&a| a > 0)
        .ok_or("escrow amount does not cover the claim fee")?;
    let mut tx = Transaction::new(
        0,
        tx_inputs,
        vec![TransactionOutput::new(amount, payout.clone())],
        0,
        SUBNETWORK_ID_NATIVE,
        0,
        vec![],
    );
    let reused = SigHashReusedValuesUnsync::new();
    let mut scripts = Vec::with_capacity(inputs.len());
    {
        let populated = PopulatedTransaction::new(&tx, entries.clone());
        for i in 0..inputs.len() {
            let hash = calc_schnorr_signature_hash(&populated, i, SIG_HASH_ALL, &reused);
            let sig =
                SECP256K1.sign_schnorr_no_aux_rand(&Message::from_digest(hash.as_bytes()), pair);
            let mut s = Vec::with_capacity(66);
            s.push(0x41);
            s.extend_from_slice(sig.as_ref());
            s.push(SIG_HASH_ALL.to_u8());
            scripts.push(s);
        }
    }
    for (input, s) in tx.inputs.iter_mut().zip(scripts) {
        input.signature_script = s;
    }
    tx.finalize();
    Ok((tx, entries))
}
