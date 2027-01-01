// Build as an example of the unmodified openai/codex rust-v0.156.0
// codex-protocol crate; see README "Full Codex decoder check".
use codex_protocol::openai_models::ModelsResponse;
use std::io::{self, Read};

fn main() {
    let mut body = String::new();
    io::stdin().read_to_string(&mut body).unwrap();
    let catalog: ModelsResponse = serde_json::from_str(&body)
        .expect("Codex 0.156.0 ModelsResponse decode");
    assert!(!catalog.models.is_empty());
    println!("Codex 0.156.0 full ModelsResponse decoded: {} models", catalog.models.len());
}
