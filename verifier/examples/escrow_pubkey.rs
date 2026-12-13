//! Prints the public key of an escrow key file; the private key is never displayed.
use secp256k1::{Keypair, SECP256K1, SecretKey};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let path = std::env::args().nth(1).ok_or("escrow key file required")?;
    let bytes = hex::decode(std::fs::read_to_string(path)?.trim())?;
    let pair = Keypair::from_secret_key(SECP256K1, &SecretKey::from_slice(&bytes)?);
    println!("{}", hex::encode(pair.x_only_public_key().0.serialize()));
    Ok(())
}
