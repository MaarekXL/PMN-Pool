//! Opening checks adapted from Keryx node feeeaad8 (v1.6.9), consensus/core/src/collateral.rs.
//! Keep this small adapter in sync when changing the pinned consensus dependency.
pub use keryx_consensus_core::collateral::{chain_part_bits, opening_body_piece, sel_part_bits};
use keryx_consensus_core::config::params::TraceRules;
use keryx_inference::TraceCommitment;

pub const PIECE_TRACE: u8 = 1;
pub const PIECE_ATTN: u8 = 2;
pub const PIECE_SEL: u8 = 32;

struct AttnProgress {
    path: Vec<u64>,
    root: [u8; 32],
}
struct TraceAudit {
    request_hash: [u8; 32],
    trace_root: [u8; 32],
    n_prompt: u32,
    n_pos: u32,
    attn: Option<AttnProgress>,
    answer_root: Option<[u8; 32]>,
}

/// Whether `body`, seeded or not, is a stage-2 trace part.
pub fn is_chain_part(body: &[u8]) -> bool {
    keryx_verifiable_inference::opening::inner_body(body).and_then(|b| b.first().copied())
        == Some(keryx_verifiable_inference::opening::VERSION_CHAIN_PART)
}

// Arguments correspond to the consensus response, draw and parent-phase bindings.
#[allow(clippy::too_many_arguments)]
pub fn verify(
    body: &[u8],
    rules: &TraceRules,
    trace: &TraceCommitment,
    request: [u8; 32],
    response: [u8; 32],
    seed: [u8; 32],
    path: &[u64],
    previous: Option<[u8; 32]>,
) -> Result<Option<[u8; 32]>, &'static str> {
    let attn = if path.is_empty() {
        None
    } else {
        Some(AttnProgress {
            path: path.to_vec(),
            root: previous.ok_or("missing verified parent phase root")?,
        })
    };
    let audit = TraceAudit {
        request_hash: request,
        trace_root: trace.trace_root,
        n_prompt: trace.n_prompt,
        n_pos: trace.n_pos,
        attn,
        answer_root: trace.tokens_root,
    };
    let piece = opening_body_piece(body);
    let is_part = piece == PIECE_TRACE && is_chain_part(body);
    match piece {
        PIECE_ATTN => match attn_opening_valid(rules, &audit, &seed, &response, body)? {
            keryx_verifiable_inference::chain::AttnStep::Done => Ok(None),
            keryx_verifiable_inference::chain::AttnStep::Next { root, .. } => Ok(Some(root)),
        },
        4 => recur_opening_valid(rules, &audit, &seed, &response, body).map(|_| None),
        8 => resid_opening_valid(rules, &audit, &seed, &response, body).map(|_| None),
        16 => decision_opening_valid(rules, &audit, &seed, &response, body).map(|_| None),
        PIECE_SEL => sel_opening_valid(rules, &audit, &seed, &response, body).map(|_| None),
        64 => comp_opening_valid(rules, &audit, &seed, &response, body).map(|_| None),
        128 => engram_opening_valid(rules, &audit, &seed, &response, body).map(|_| None),
        _ if is_part && chain_part_bits(body).is_none() => Err("trace part indices"),
        _ if is_part => trace_part_valid(rules, &audit, &seed, &response, body).map(|_| None),
        _ => trace_opening_valid(rules, &audit, &seed, &response, body).map(|_| None),
    }
}

fn trace_opening_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<(), &'static str> {
    use keryx_verifiable_inference::{chain, draw::POINTS, opening::Opening, prefix, verify};
    let Some(opening) = Opening::decode(body) else {
        return Err("malformed body");
    };
    if &opening.response_txid != txid {
        return Err("response id mismatch");
    }
    if opening.points.len() != POINTS as usize {
        return Err("point count");
    }
    let mut resp = verify::ResponseCtx {
        trace_root: audit.trace_root,
        n_prompt: audit.n_prompt,
        n_pos: audit.n_pos,
    };
    if let Some(cc) = &rules.chain {
        let (Some(pc), Some(pp)) = (&rules.prefix, &opening.prefix) else {
            return Err("stage-2 part missing");
        };
        if opening.resid.is_some() {
            return Err("residual point in the trace piece");
        }
        resp.trace_root = split_trace_root(rules, audit, &opening.roots)?;
        if opening.links.len() != opening.points.len()
            || opening.experts.len() != opening.points.len()
        {
            return Err("link count");
        }
        for (i, (p, (tok, link))) in opening.points.iter().zip(&opening.links).enumerate() {
            let ids = opening.experts.get(i).and_then(Option::as_ref);
            if chain::verify_chain_point(&rules.ctx, cc, &resp, seed, i as u32, p, *tok, link, ids)
                .is_err()
            {
                return Err(if i == 0 { "point 0" } else { "point 1" });
            }
        }
        return chain::verify_chain_prefix_point(
            &rules.ctx,
            cc,
            pc,
            &resp,
            seed,
            &audit.request_hash,
            pp,
        )
        .map(|_| ())
        .map_err(|_| "prefix point");
    }
    if opening.resid.is_some() {
        return Err("stage-2 opening before its rule");
    }
    for (i, p) in opening.points.iter().enumerate() {
        if verify::verify_point(&rules.ctx, &resp, seed, i as u32, p).is_err() {
            return Err(if i == 0 { "point 0" } else { "point 1" });
        }
    }
    match (&rules.prefix, &opening.prefix) {
        (None, _) => Ok(()),
        (Some(_), None) => Err("prefix point missing"),
        (Some(pc), Some(p)) => {
            prefix::verify_prefix_point(&rules.ctx, pc, &resp, seed, &audit.request_hash, p)
                .map(|_| ())
                .map_err(|_| "prefix point")
        }
    }
}

fn trace_part_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<(), &'static str> {
    use keryx_verifiable_inference::{
        chain,
        opening::{ChainPart, inner_body},
        verify,
    };
    let (Some(cc), Some(pc), true) = (&rules.chain, &rules.prefix, rules.chain_parts) else {
        return Err("trace part before its rule");
    };
    let Some(part) = inner_body(body).and_then(|b| ChainPart::decode(&b)) else {
        return Err("malformed body");
    };
    if &part.response_txid != txid {
        return Err("response id mismatch");
    }
    let trace_root = split_trace_root(rules, audit, &part.roots)?;
    let resp = verify::ResponseCtx {
        trace_root,
        n_prompt: audit.n_prompt,
        n_pos: audit.n_pos,
    };
    for p in &part.points {
        if chain::verify_chain_point_half(
            &rules.ctx,
            cc,
            &resp,
            seed,
            p.index as u32,
            &p.point,
            p.tok,
            &p.link,
            p.experts.as_ref(),
            p.half,
        )
        .is_err()
        {
            return Err(if p.index == 0 { "point 0" } else { "point 1" });
        }
    }
    match &part.prefix {
        Some(pp) => chain::verify_chain_prefix_point(
            &rules.ctx,
            cc,
            pc,
            &resp,
            seed,
            &audit.request_hash,
            pp,
        )
        .map(|_| ())
        .map_err(|_| "prefix point"),
        None => Ok(()),
    }
}

/// Position root a stage-2 piece is checked against: the split position root under the attention
/// rule, the trace root otherwise.
fn split_trace_root(
    rules: &TraceRules,
    audit: &TraceAudit,
    roots: &Option<([u8; 32], [u8; 32])>,
) -> Result<[u8; 32], &'static str> {
    match (rules.attention, roots) {
        (true, Some((pos_root, seq_root))) => {
            if keryx_verifiable_inference::seq::trace_root(pos_root, seq_root) != audit.trace_root {
                return Err("trace root split");
            }
            Ok(*pos_root)
        }
        (true, None) => Err("sequence root missing"),
        (false, Some(_)) => Err("sequence root before its rule"),
        (false, None) => Ok(audit.trace_root),
    }
}

fn resp_ctx(audit: &TraceAudit) -> keryx_verifiable_inference::verify::ResponseCtx {
    keryx_verifiable_inference::verify::ResponseCtx {
        trace_root: audit.trace_root,
        n_prompt: audit.n_prompt,
        n_pos: audit.n_pos,
    }
}

fn resid_opening_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<(), &'static str> {
    use keryx_verifiable_inference::{
        chain,
        opening::{ResidOpening, inner_body},
        verify,
    };
    let op = inner_body(body)
        .as_deref()
        .and_then(ResidOpening::decode)
        .ok_or("malformed residual body")?;
    if &op.response_txid != txid {
        return Err("response id mismatch");
    }
    let cc = rules
        .chain
        .as_ref()
        .ok_or("residual piece before its rule")?;
    let trace_root = split_trace_root(rules, audit, &op.roots)?;
    let resp = verify::ResponseCtx {
        trace_root,
        n_prompt: audit.n_prompt,
        n_pos: audit.n_pos,
    };
    chain::verify_resid_opening(&rules.ctx, cc, &resp, seed, &op).map_err(|_| "residual point")
}

fn recur_opening_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<(), &'static str> {
    use keryx_verifiable_inference::{
        opening::{RecurOpening, inner_body},
        recur,
    };
    let op = inner_body(body)
        .as_deref()
        .and_then(RecurOpening::decode)
        .ok_or("malformed recurrent body")?;
    if &op.response_txid != txid {
        return Err("response id mismatch");
    }
    let cc = rules
        .chain
        .as_ref()
        .ok_or("recurrence without stage-2 rules")?;
    recur::verify_recur_point(&rules.ctx, cc, &resp_ctx(audit), seed, &op)
        .map_err(|_| "recurrent point")
}

fn decision_opening_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<(), &'static str> {
    use keryx_verifiable_inference::{
        decision,
        opening::{DecisionOpening, inner_body},
        verify,
    };
    let op = inner_body(body)
        .as_deref()
        .and_then(DecisionOpening::decode)
        .ok_or("malformed decision body")?;
    if &op.response_txid != txid {
        return Err("response id mismatch");
    }
    let (Some(cc), Some(dc)) = (rules.chain.as_ref(), rules.decision.as_ref()) else {
        return Err("decision without its rules");
    };
    let answer_root = audit.answer_root.ok_or("no committed answer")?;
    let trace_root = split_trace_root(rules, audit, &op.roots)?;
    let resp = verify::ResponseCtx {
        trace_root,
        n_prompt: audit.n_prompt,
        n_pos: audit.n_pos,
    };
    decision::verify_decision_opening(&rules.ctx, cc, dc, &resp, seed, &answer_root, &op)
        .map_err(|_| "decision point")
}

fn sel_opening_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<(), &'static str> {
    use keryx_verifiable_inference::{
        dsa, dsv41,
        opening::{CompSelOpening, SelOpeningPoint, inner_body},
    };
    let inner = inner_body(body).ok_or("malformed selection body")?;
    let cc = rules.chain.as_ref().ok_or("selection without its rules")?;
    let resp = resp_ctx(audit);
    if let Some(op) = CompSelOpening::decode(&inner) {
        if &op.response_txid != txid {
            return Err("response id mismatch");
        }
        return dsv41::verify_comp_sel_point(&rules.ctx, cc, &resp, seed, &op)
            .map_err(|_| "selection point");
    }
    let op = SelOpeningPoint::decode(&inner).ok_or("malformed selection body")?;
    if &op.response_txid != txid {
        return Err("response id mismatch");
    }
    dsa::verify_sel_point(&rules.ctx, cc, &resp, seed, &op).map_err(|_| "selection point")
}

fn comp_opening_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<(), &'static str> {
    use keryx_verifiable_inference::{
        dsv41,
        opening::{CompOpeningPoint, inner_body},
    };
    let op = inner_body(body)
        .as_deref()
        .and_then(CompOpeningPoint::decode)
        .ok_or("malformed compressed row body")?;
    if &op.response_txid != txid {
        return Err("response id mismatch");
    }
    let cc = rules
        .chain
        .as_ref()
        .ok_or("compressed row without its rules")?;
    dsv41::verify_comp_point(&rules.ctx, cc, &resp_ctx(audit), seed, &op)
        .map_err(|_| "compressed row point")
}

fn engram_opening_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<(), &'static str> {
    use keryx_verifiable_inference::{
        engram,
        opening::{EngramOpening, inner_body},
    };
    let op = inner_body(body)
        .as_deref()
        .and_then(EngramOpening::decode)
        .ok_or("malformed n-gram lookup body")?;
    if &op.response_txid != txid {
        return Err("response id mismatch");
    }
    let cc = rules
        .chain
        .as_ref()
        .ok_or("n-gram lookup without its rules")?;
    engram::verify_engram_point(&rules.ctx, cc, &resp_ctx(audit), seed, &op)
        .map_err(|_| "n-gram lookup point")
}

fn attn_opening_valid(
    rules: &TraceRules,
    audit: &TraceAudit,
    seed: &[u8; 32],
    txid: &[u8; 32],
    body: &[u8],
) -> Result<keryx_verifiable_inference::chain::AttnStep, &'static str> {
    use keryx_verifiable_inference::{
        chain, dsv41,
        opening::{AttnOpening, CompAttnOpening, inner_body},
    };
    let inner = inner_body(body).ok_or("malformed attention body")?;
    let (path, root) = match &audit.attn {
        Some(p) => (&p.path[..], Some(&p.root)),
        None => (&[][..], None),
    };
    let cc = rules
        .chain
        .as_ref()
        .ok_or("attention without stage-2 rules")?;
    let resp = resp_ctx(audit);
    if let Some(op) = CompAttnOpening::decode(&inner) {
        if &op.response_txid != txid {
            return Err("response id mismatch");
        }
        return dsv41::verify_comp_attn_phase(&rules.ctx, cc, &resp, seed, path, root, &op)
            .map_err(|_| "attention point");
    }
    let op = AttnOpening::decode(&inner).ok_or("malformed attention body")?;
    if &op.response_txid != txid {
        return Err("response id mismatch");
    }
    chain::verify_attn_phase(&rules.ctx, cc, &resp, seed, path, root, &op)
        .map_err(|_| "attention point")
}
