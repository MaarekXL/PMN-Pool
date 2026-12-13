use super::*;
use keryx_consensus_core::collateral::{escrow_delegation_message, verify_responder_signature};
use std::{
    path::PathBuf,
    sync::atomic::{AtomicUsize, Ordering},
};

static NEXT: AtomicUsize = AtomicUsize::new(0);

struct Fixture {
    dir: PathBuf,
    init: Request,
}
impl Fixture {
    fn new() -> Self {
        let parent = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("target/runtime-tests");
        std::fs::create_dir_all(&parent).unwrap();
        let dir = parent.join(format!(
            "{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::Relaxed)
        ));
        std::fs::create_dir(&dir).unwrap();
        // Fixed keys are confined to offline test fixtures and never used for mining.
        let escrow = Keypair::from_secret_key(SECP256K1, &SecretKey::from_slice(&[7; 32]).unwrap());
        let payout = Keypair::from_secret_key(SECP256K1, &SecretKey::from_slice(&[9; 32]).unwrap());
        let address = keryx_addresses::Address::new(
            keryx_addresses::Prefix::Testnet,
            keryx_addresses::Version::PubKey,
            &payout.x_only_public_key().0.serialize(),
        );
        let cert = SECP256K1.sign_schnorr_no_aux_rand(
            &Message::from_digest(escrow_delegation_message(
                &escrow.x_only_public_key().0.serialize(),
            )),
            &payout,
        );
        std::fs::write(dir.join("escrow.key"), hex::encode([7; 32])).unwrap();
        Self {
            init: Request {
                op: "init".into(),
                network: "testnet".into(),
                payout: address.to_string(),
                cert: cert.to_string(),
                key_file: dir.join("escrow.key").to_string_lossy().into_owned(),
                ..Default::default()
            },
            dir,
        }
    }
    fn identity(&self) -> Identity {
        init(&self.init).unwrap().0
    }
}
impl Drop for Fixture {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(self.dir.join("escrow.key"));
        let _ = std::fs::remove_dir(&self.dir);
    }
}

#[test]
fn delegation_is_checked_against_payout_and_network() {
    let mut fixture = Fixture::new();
    let (_, metadata) = init(&fixture.init).unwrap();
    assert_eq!(metadata["ok"], true);
    assert_ne!(metadata["identity"], metadata["pubkey"]);
    fixture.init.network = "mainnet".into();
    assert!(init(&fixture.init).is_err());
    fixture.init.network = "testnet".into();
    fixture.init.cert.replace_range(..2, "00");
    assert!(init(&fixture.init).is_err());
}

#[test]
fn invalid_payout_and_key_files_are_refused() {
    let mut fixture = Fixture::new();
    fixture.init.payout.push('q');
    assert!(init(&fixture.init).is_err());
    fixture.init.payout.pop();
    std::fs::write(&fixture.init.key_file, "invalid secret").unwrap();
    assert!(init(&fixture.init).is_err());
}

fn sealed_answer(id: &Identity) -> (Request, keryx_inference::PrivateRequestSecret) {
    let (payload, secret) = keryx_inference::seal_request(
        Lineup::H14.tiers()[2].model_id,
        16,
        100_000_000,
        1,
        b"Test prompt",
        &[id.pubkey],
    )
    .unwrap();
    let ids: Vec<u32> = vec![42, 43];
    let tokens: Vec<_> = ids.iter().flat_map(|id| id.to_le_bytes()).collect();
    let trace = TraceCommitment {
        trace_root: [5; 32],
        n_prompt: 4,
        n_pos: 6,
        stage: 2,
        tokens_root: Some(*blake3::hash(&tokens).as_bytes()),
    };
    (
        Request {
            op: "answer".into(),
            payload: hex::encode(payload.serialize()),
            request: hex::encode([8; 32]),
            text: B64.encode(b"answer"),
            body: hex::encode(answer::encode(b"answer", &ids)),
            trace: hex::encode(trace.to_bytes()),
            daa: TESTNET_H16_ACTIVATION_DAA,
            ..Default::default()
        },
        secret,
    )
}

#[test]
fn private_answer_roundtrip_has_valid_signature_and_request_binding() {
    let fixture = Fixture::new();
    let id = fixture.identity();
    let (request, secret) = sealed_answer(&id);
    let reply = check(request, &id).unwrap();
    let wire = hex::decode(reply["payload"].as_str().unwrap()).unwrap();
    let response = AiResponsePayload::deserialize(&wire).unwrap();
    let signer = response.responder.unwrap();
    assert!(verify_responder_signature(
        &signer.escrow_pubkey,
        &signer.signature,
        &response.signed_bytes()
    ));
    let plain = keryx_inference::open_response(
        &secret,
        &[8; 32],
        &id.pubkey,
        response.private_body.as_deref().unwrap(),
    )
    .unwrap();
    assert_eq!(
        answer::decode(&plain).unwrap(),
        (&b"answer"[..], vec![42, 43])
    );
    assert!(
        keryx_inference::open_response(
            &secret,
            &[6; 32],
            &id.pubkey,
            response.private_body.as_deref().unwrap()
        )
        .is_err()
    );
    assert!(
        !wire
            .windows(b"answer".len())
            .any(|window| window == b"answer")
    );
}

#[test]
fn answer_rejects_text_or_token_commitment_tampering() {
    let fixture = Fixture::new();
    let id = fixture.identity();
    let (mut request, _) = sealed_answer(&id);
    request.text = B64.encode(b"changed text");
    assert!(check(request, &id).is_err());
    let (mut request, _) = sealed_answer(&id);
    request.body = hex::encode(answer::encode(b"answer", &[44, 43]));
    assert!(check(request, &id).is_err());
    let (mut request, _) = sealed_answer(&id);
    let mut trace = hex::decode(&request.trace).unwrap();
    trace[40] = 1;
    request.trace = hex::encode(trace);
    assert!(check(request, &id).is_err());
}

#[test]
fn request_rejects_an_unlisted_recipient() {
    let fixture = Fixture::new();
    let id = fixture.identity();
    let another = keryx_inference::escrow_pubkey_of(&[3; 32]).unwrap();
    let (payload, _) = keryx_inference::seal_request(
        Lineup::H14.tiers()[2].model_id,
        16,
        100_000_000,
        1,
        b"private",
        &[another],
    )
    .unwrap();
    let request = Request {
        op: "request".into(),
        payload: hex::encode(payload.serialize()),
        ..Default::default()
    };
    assert!(check(request, &id).is_err());
}

#[test]
fn proof_gate_and_malformed_proofs_fail_closed() {
    let fixture = Fixture::new();
    let id = fixture.identity();
    for daa in [
        TESTNET_H15_ACTIVATION_DAA - 1,
        TESTNET_H15_ACTIVATION_DAA,
        TESTNET_H16_ACTIVATION_DAA - 1,
        TESTNET_H16_ACTIVATION_DAA,
    ] {
        let request = Request {
            op: "proof".into(),
            daa,
            proof: hex::encode([0; 73]),
            ..Default::default()
        };
        assert!(
            check(request, &id).is_err(),
            "invalid proof accepted at DAA {daa}"
        );
    }
}

#[test]
fn opening_bundle_bounds_and_trailing_bytes_are_enforced() {
    let body = vec![1, 2, 3];
    let mut bundle = vec![0xB0, 1];
    bundle.extend_from_slice(&(body.len() as u32).to_le_bytes());
    bundle.extend_from_slice(&body);
    assert_eq!(unbundle(&bundle).unwrap(), vec![body]);
    bundle.push(0);
    assert!(unbundle(&bundle).is_err());
    for bad in [
        &[0xB0][..],
        &[0xB0, 0],
        &[0xB0, 17],
        &[0xB0, 1, 3, 0, 0, 0, 1],
    ] {
        assert!(unbundle(bad).is_err());
    }
}

#[test]
fn unknown_json_fields_are_not_silently_ignored() {
    assert!(
        serde_json::from_str::<Request>(r#"{"op":"init","payout_override":"attacker"}"#).is_err()
    );
}

fn sealed_request(
    id: &Identity,
    tier: usize,
    max_tokens: u32,
) -> (Vec<u8>, keryx_inference::PrivateRequestSecret) {
    let (payload, secret) = keryx_inference::seal_request(
        Lineup::H18.tiers()[tier].model_id,
        max_tokens,
        100_000_000,
        1,
        b"Test prompt",
        &[id.pubkey],
    )
    .unwrap();
    (payload.serialize(), secret)
}

fn decision_answer(id: &Identity) -> (Request, Vec<u8>) {
    let (payload, _) = sealed_request(id, 0, 0);
    let plain = decision::DecisionAnswer {
        positions: vec![3, 6],
        scores: vec![1.5, -0.5],
    }
    .encode();
    let trace = TraceCommitment {
        trace_root: [5; 32],
        n_prompt: 8,
        n_pos: 8,
        stage: 2,
        tokens_root: Some(decision::DecisionAnswer::commitment(&plain)),
    };
    (
        Request {
            op: "answer".into(),
            payload: hex::encode(payload),
            request: hex::encode([8; 32]),
            text: B64.encode(b"yes"),
            body: hex::encode(answer::encode(&plain, &[])),
            trace: hex::encode(trace.to_bytes()),
            daa: TESTNET_H18_ACTIVATION_DAA + 10,
            request_daa: TESTNET_H18_ACTIVATION_DAA + 5,
            ..Default::default()
        },
        plain,
    )
}

#[test]
fn h18_decision_answer_is_signed_with_its_commitment() {
    let fixture = Fixture::new();
    let id = fixture.identity();
    let (request, _) = decision_answer(&id);
    let reply = check(request, &id).unwrap();
    let response =
        AiResponsePayload::deserialize(&hex::decode(reply["payload"].as_str().unwrap()).unwrap())
            .unwrap();
    assert!(response.responder.is_some());
}

#[test]
fn h18_decision_answer_rejects_tampering() {
    let fixture = Fixture::new();
    let id = fixture.identity();
    let (mut request, plain) = decision_answer(&id);
    let mut other = plain.clone();
    other[9] ^= 1;
    request.body = hex::encode(answer::encode(&other, &[]));
    assert!(check(request, &id).is_err());
    let (mut request, plain) = decision_answer(&id);
    request.body = hex::encode(answer::encode(&plain, &[42]));
    assert!(check(request, &id).is_err());
    let (mut request, _) = decision_answer(&id);
    let mut trace = TraceCommitment::from_bytes(&hex::decode(&request.trace).unwrap()).unwrap();
    trace.n_pos += 1;
    request.trace = hex::encode(trace.to_bytes());
    assert!(check(request, &id).is_err());
}

#[test]
fn h18_generation_budget_must_match_the_tier() {
    let fixture = Fixture::new();
    let id = fixture.identity();
    let ask = |tier: usize, max_tokens: u32| {
        let (payload, _) = sealed_request(&id, tier, max_tokens);
        check(
            Request {
                op: "request".into(),
                payload: hex::encode(payload),
                request_daa: TESTNET_H18_ACTIVATION_DAA,
                ..Default::default()
            },
            &id,
        )
    };
    let decision = ask(0, 0).unwrap();
    assert_eq!(
        (decision["tier"].as_u64(), decision["decision"].as_bool()),
        (Some(0), Some(true))
    );
    assert!(ask(0, 16).is_err());
    let text = ask(2, 16).unwrap();
    assert_eq!(
        (text["tier"].as_u64(), text["decision"].as_bool()),
        (Some(2), Some(false))
    );
    assert!(ask(2, 0).is_err());
}

#[test]
fn h18_text_answer_uses_the_h18_lineup() {
    let fixture = Fixture::new();
    let id = fixture.identity();
    let (payload, _) = sealed_request(&id, 2, 16);
    let (mut request, _) = sealed_answer(&id);
    request.payload = hex::encode(payload);
    request.request_daa = TESTNET_H18_ACTIVATION_DAA;
    assert!(check(request, &id).is_ok());
    let (mut request, _) = sealed_answer(&id);
    request.request_daa = TESTNET_H18_ACTIVATION_DAA;
    assert!(check(request, &id).is_err());
}

#[test]
fn init_lists_both_lineups() {
    let fixture = Fixture::new();
    let (_, value) = init(&fixture.init).unwrap();
    let models = value["models"].as_array().unwrap();
    assert_eq!(
        models.len(),
        Lineup::H14.tiers().len() + Lineup::H18.tiers().len()
    );
}

mod escrow_claim {
    use super::*;
    use crate::claim::{self, ClaimInput};
    use keryx_consensus_core::{
        collateral::SERVICE_BOND_CSV_WINDOW_BLOCKS, hashing::sighash::SigHashReusedValuesUnsync,
        tx::PopulatedTransaction,
    };
    use keryx_txscript::{SigCacheKey, TxScriptEngine, caches::Cache};

    fn inputs(n: usize) -> Vec<ClaimInput> {
        (0..n)
            .map(|i| ClaimInput {
                txid: hex::encode([i as u8 + 1; 32]),
                index: 1,
                amount: 100_000_000,
                daa: 1_000,
            })
            .collect()
    }

    fn verify(
        tx: &keryx_consensus_core::tx::Transaction,
        entries: Vec<keryx_consensus_core::tx::UtxoEntry>,
    ) -> bool {
        let populated = PopulatedTransaction::new(tx, entries);
        let reused = SigHashReusedValuesUnsync::new();
        let cache = Cache::<SigCacheKey, bool>::new(16);
        (0..tx.inputs.len()).all(|i| {
            TxScriptEngine::from_transaction_input(
                &populated,
                &tx.inputs[i],
                i,
                &populated.entries[i],
                &reused,
                &cache,
            )
            .execute()
            .is_ok()
        })
    }

    #[test]
    fn escrow_script_matches_the_coinbase_layout() {
        let script = claim::escrow_script(&[0x11; 32], SERVICE_BOND_CSV_WINDOW_BLOCKS).unwrap();
        let mut expected = vec![0x03, 0xc0, 0x15, 0x0c, 0xb1, 0x20];
        expected.extend_from_slice(&[0x11; 32]);
        expected.push(0xac);
        assert_eq!(script.script(), &expected[..]);
        assert_eq!(script.version(), 0);
    }

    #[test]
    fn claim_passes_the_consensus_script_engine() {
        let fixture = Fixture::new();
        let id = fixture.identity();
        let (tx, entries) = claim::build(
            &id.pair,
            &id.payout_script,
            &inputs(3),
            SERVICE_BOND_CSV_WINDOW_BLOCKS,
        )
        .unwrap();
        assert_eq!(
            tx.outputs[0].value,
            3 * 100_000_000 - claim::CLAIM_FEE_SOMPI
        );
        assert!(verify(&tx, entries));
    }

    #[test]
    fn tampered_or_early_claims_fail_the_script_engine() {
        let fixture = Fixture::new();
        let id = fixture.identity();
        let (mut tx, entries) = claim::build(
            &id.pair,
            &id.payout_script,
            &inputs(2),
            SERVICE_BOND_CSV_WINDOW_BLOCKS,
        )
        .unwrap();
        tx.inputs[1].signature_script[10] ^= 1;
        assert!(!verify(&tx, entries));
        let (mut tx, entries) = claim::build(
            &id.pair,
            &id.payout_script,
            &inputs(1),
            SERVICE_BOND_CSV_WINDOW_BLOCKS,
        )
        .unwrap();
        tx.inputs[0].sequence = SERVICE_BOND_CSV_WINDOW_BLOCKS - 1;
        assert!(!verify(&tx, entries));
    }

    #[test]
    fn claim_rejects_empty_oversized_and_unfunded_batches() {
        let fixture = Fixture::new();
        let id = fixture.identity();
        assert!(
            claim::build(
                &id.pair,
                &id.payout_script,
                &[],
                SERVICE_BOND_CSV_WINDOW_BLOCKS
            )
            .is_err()
        );
        assert!(
            claim::build(
                &id.pair,
                &id.payout_script,
                &inputs(claim::MAX_CLAIM_INPUTS + 1),
                SERVICE_BOND_CSV_WINDOW_BLOCKS
            )
            .is_err()
        );
        let mut small = inputs(1);
        small[0].amount = claim::CLAIM_FEE_SOMPI;
        assert!(
            claim::build(
                &id.pair,
                &id.payout_script,
                &small,
                SERVICE_BOND_CSV_WINDOW_BLOCKS
            )
            .is_err()
        );
    }
}
