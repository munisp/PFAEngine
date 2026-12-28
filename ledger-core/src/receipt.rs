//! receipt — PROOF OF PENSION: Rust mirror of internal/proof (Wave 33).
//!
//! Byte-identical canonical receipt format and SHA-256 hashing so a
//! member, auditor or regulator running EITHER implementation recomputes
//! the same receipt hash from the receipt fields alone. The canonical
//! form (v1), pipe-joined, hashed with SHA-256 (lowercase hex):
//!
//!   pfaengine/proof-receipt/v1|{tenant}|{entry_id}|{reference}|
//!   {amount_kobo}|{posted_at(RFC3339Nano, UTC)}|{prev_hash}
//!
//! amount_kobo is the entry's total debits; genesis prev_hash is 64
//! ASCII zeros. Chain semantics: every receipt commits to its
//! predecessor's hash, so deleting or inserting a receipt breaks every
//! subsequent link (see docs/PROOF-OF-PENSION.md).
//!
//! The crate has no external dependencies, so SHA-256 (FIPS 180-4) is
//! implemented here — the test vectors below pin it against both the
//! FIPS examples and the Go reference output (internal/proof, which uses
//! crypto/sha256).

/// The prev_hash of every tenant's first receipt.
pub const GENESIS_HASH: &str =
    "0000000000000000000000000000000000000000000000000000000000000000";

/// Domain-separation prefix (v1) of the canonical receipt string.
pub const CANONICAL_PREFIX: &str = "pfaengine/proof-receipt/v1";

/// One hash-chained proof receipt (mirror of Go proof.Receipt; the
/// posted_at string is the exact RFC3339Nano UTC rendering the Go side
/// hashed — the string is hashed verbatim, never re-parsed).
#[derive(Clone, Debug)]
pub struct Receipt {
    pub tenant_id: String,
    pub entry_id: String,
    pub reference: String,
    pub amount_kobo: i64,
    pub posted_at: String,
    pub prev_hash: String,
    pub receipt_hash: String,
}

/// canonical_receipt_string builds the exact pipe-joined string a
/// receipt hash commits to (Go: proof.CanonicalReceiptString).
pub fn canonical_receipt_string(
    tenant_id: &str,
    entry_id: &str,
    reference: &str,
    amount_kobo: i64,
    posted_at: &str,
    prev_hash: &str,
) -> String {
    [
        CANONICAL_PREFIX,
        tenant_id,
        entry_id,
        reference,
        &amount_kobo.to_string(),
        posted_at,
        prev_hash,
    ]
    .join("|")
}

/// receipt_hash is sha256 hex over the canonical receipt string
/// (Go: proof.ComputeReceiptHash).
pub fn receipt_hash(
    tenant_id: &str,
    entry_id: &str,
    reference: &str,
    amount_kobo: i64,
    posted_at: &str,
    prev_hash: &str,
) -> String {
    sha256_hex(canonical_receipt_string(
        tenant_id, entry_id, reference, amount_kobo, posted_at, prev_hash,
    ).as_bytes())
}

/// ChainBreak identifies the first receipt where the chain fails:
/// either its prev_hash does not match the previous receipt's hash
/// (deletion/insertion) or its receipt_hash does not recompute (edit).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChainBreak {
    pub position: usize,
    pub entry_id: String,
}

/// verify_chain walks a tenant's receipts in order from genesis and
/// returns Err(ChainBreak) at the first broken link (Go:
/// proof.Engine.VerifyChain). An empty chain is valid.
pub fn verify_chain(receipts: &[Receipt]) -> Result<(), ChainBreak> {
    let mut prev = GENESIS_HASH.to_string();
    for (i, r) in receipts.iter().enumerate() {
        let want = receipt_hash(
            &r.tenant_id,
            &r.entry_id,
            &r.reference,
            r.amount_kobo,
            &r.posted_at,
            &prev,
        );
        if r.prev_hash != prev || r.receipt_hash != want {
            return Err(ChainBreak {
                position: i,
                entry_id: r.entry_id.clone(),
            });
        }
        prev = r.receipt_hash.clone();
    }
    Ok(())
}

// ---------------------------------------------------------------------
// SHA-256 (FIPS 180-4), dependency-free.
// ---------------------------------------------------------------------

const K: [u32; 64] = [
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
];

const H0: [u32; 8] = [
    0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
];

/// sha256_hex computes the lowercase-hex SHA-256 digest of `data`.
pub fn sha256_hex(data: &[u8]) -> String {
    let mut h = H0;
    let bitlen = (data.len() as u64).wrapping_mul(8);
    let mut msg = data.to_vec();
    msg.push(0x80);
    while msg.len() % 64 != 56 {
        msg.push(0);
    }
    msg.extend_from_slice(&bitlen.to_be_bytes());
    let mut w = [0u32; 64];
    for block in msg.chunks_exact(64) {
        for i in 0..16 {
            w[i] = u32::from_be_bytes([block[4 * i], block[4 * i + 1], block[4 * i + 2], block[4 * i + 3]]);
        }
        for i in 16..64 {
            let s0 = w[i - 15].rotate_right(7) ^ w[i - 15].rotate_right(18) ^ (w[i - 15] >> 3);
            let s1 = w[i - 2].rotate_right(17) ^ w[i - 2].rotate_right(19) ^ (w[i - 2] >> 10);
            w[i] = w[i - 16]
                .wrapping_add(s0)
                .wrapping_add(w[i - 7])
                .wrapping_add(s1);
        }
        let [mut a, mut b, mut c, mut d, mut e, mut f, mut g, mut hh] = h;
        for i in 0..64 {
            let s1 = e.rotate_right(6) ^ e.rotate_right(11) ^ e.rotate_right(25);
            let ch = (e & f) ^ ((!e) & g);
            let t1 = hh
                .wrapping_add(s1)
                .wrapping_add(ch)
                .wrapping_add(K[i])
                .wrapping_add(w[i]);
            let s0 = a.rotate_right(2) ^ a.rotate_right(13) ^ a.rotate_right(22);
            let maj = (a & b) ^ (a & c) ^ (b & c);
            let t2 = s0.wrapping_add(maj);
            hh = g;
            g = f;
            f = e;
            e = d.wrapping_add(t1);
            d = c;
            c = b;
            b = a;
            a = t1.wrapping_add(t2);
        }
        h[0] = h[0].wrapping_add(a);
        h[1] = h[1].wrapping_add(b);
        h[2] = h[2].wrapping_add(c);
        h[3] = h[3].wrapping_add(d);
        h[4] = h[4].wrapping_add(e);
        h[5] = h[5].wrapping_add(f);
        h[6] = h[6].wrapping_add(g);
        h[7] = h[7].wrapping_add(hh);
    }
    let mut out = String::with_capacity(64);
    for word in h {
        out.push_str(&format!("{word:08x}"));
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sha256_fips_vectors() {
        // FIPS 180-4 examples.
        assert_eq!(
            sha256_hex(b""),
            "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
        );
        assert_eq!(
            sha256_hex(b"abc"),
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        );
        // Multi-block (> 55 bytes) padding path.
        assert_eq!(
            sha256_hex(b"abcdbcdecdefdefgefghfghighijhijkijkljklmklmnlmnomnopnopq"),
            "248d6a61d20638b8e5c026930c3e6039a33ce45964ff2167f6ecedd419db06c1"
        );
    }

    /// Cross-language contract vectors produced by the Go reference
    /// (internal/proof TestCrossLanguageVectors, crypto/sha256). The Rust
    /// side MUST reproduce these byte-for-byte.
    #[test]
    fn go_cross_language_vectors() {
        // Vector 1: genesis receipt (prev = 64 zeros), whole-second time.
        let v1_canon = canonical_receipt_string(
            "demo-pfa",
            "le-1",
            "contrib:demo-pfa|acme-ltd|2026-03|PEN1001|770000",
            770000,
            "2026-03-10T12:00:00Z",
            GENESIS_HASH,
        );
        assert_eq!(
            v1_canon,
            "pfaengine/proof-receipt/v1|demo-pfa|le-1|contrib:demo-pfa|acme-ltd|2026-03|PEN1001|770000|770000|2026-03-10T12:00:00Z|0000000000000000000000000000000000000000000000000000000000000000"
        );
        let v1_hash = receipt_hash(
            "demo-pfa",
            "le-1",
            "contrib:demo-pfa|acme-ltd|2026-03|PEN1001|770000",
            770000,
            "2026-03-10T12:00:00Z",
            GENESIS_HASH,
        );
        assert_eq!(
            v1_hash,
            "4938e51681a6f5f76fb8ca6b358d8c5a59064ac4f8e0427615ed7e8beb4a5bf7"
        );

        // Vector 2: chained receipt, nanosecond time (RFC3339Nano).
        let v2_hash = receipt_hash(
            "demo-pfa",
            "le-2",
            "contrib:demo-pfa|acme-ltd|2026-03|PEN1002|125050",
            125050,
            "2026-03-10T12:00:01.123456789Z",
            &v1_hash,
        );
        assert_eq!(
            v2_hash,
            "82eabaea84e5fac48bde1a77f45d0d3047da6d21057cbea6bcb77e41477c8ebc"
        );

        // Vector 3: different tenant (tenant is in the canonical string),
        // arbitrary prev hash, max-precision nanoseconds.
        let v3_hash = receipt_hash(
            "lagos-pension",
            "le-7",
            "fcy:usd|diaspora|PEN2007|5000000",
            5000000,
            "2026-03-31T23:59:59.999999999Z",
            "abababababababababababababababababababababababababababababababab",
        );
        assert_eq!(
            v3_hash,
            "2d5ad76b50ab47d96709e0fa1cd14ec221994481f5702d299659d60c4ce9fe24"
        );
    }

    fn rc(pos: usize, tenant: &str, entry: &str, amount: i64, prev: &str) -> Receipt {
        let r = Receipt {
            tenant_id: tenant.into(),
            entry_id: entry.into(),
            reference: format!("contrib:{tenant}|emp|2026-03|PEN{pos}|{amount}"),
            amount_kobo: amount,
            posted_at: format!("2026-03-10T12:00:{pos:02}Z"),
            prev_hash: prev.into(),
            receipt_hash: String::new(),
        };
        let h = receipt_hash(
            &r.tenant_id,
            &r.entry_id,
            &r.reference,
            r.amount_kobo,
            &r.posted_at,
            &r.prev_hash,
        );
        Receipt {
            receipt_hash: h,
            ..r
        }
    }

    #[test]
    fn verify_chain_accepts_sound_chain() {
        let r1 = rc(1, "t1", "le-1", 1000, GENESIS_HASH);
        let r2 = rc(2, "t1", "le-2", 2000, &r1.receipt_hash);
        let r3 = rc(3, "t1", "le-3", 3000, &r2.receipt_hash);
        assert_eq!(verify_chain(&[r1, r2, r3]), Ok(()));
        // An empty chain is valid (genesis head).
        assert_eq!(verify_chain(&[]), Ok(()));
    }

    #[test]
    fn verify_chain_detects_edit() {
        let r1 = rc(1, "t1", "le-1", 1000, GENESIS_HASH);
        let mut r2 = rc(2, "t1", "le-2", 2000, &r1.receipt_hash);
        r2.amount_kobo = 9999; // silent edit: hash no longer recomputes
        let brk = verify_chain(&[r1, r2]).unwrap_err();
        assert_eq!(brk, ChainBreak { position: 1, entry_id: "le-2".into() });
    }

    #[test]
    fn verify_chain_detects_deletion() {
        let r1 = rc(1, "t1", "le-1", 1000, GENESIS_HASH);
        let r2 = rc(2, "t1", "le-2", 2000, &r1.receipt_hash);
        let r3 = rc(3, "t1", "le-3", 3000, &r2.receipt_hash);
        // Drop the middle receipt: r3.prev_hash dangles.
        let brk = verify_chain(&[r1, r3]).unwrap_err();
        assert_eq!(brk, ChainBreak { position: 1, entry_id: "le-3".into() });
    }

    #[test]
    fn verify_chain_genesis_must_be_zeros() {
        let r1 = rc(1, "t1", "le-1", 1000, "abcd");
        let brk = verify_chain(&[r1]).unwrap_err();
        assert_eq!(brk.position, 0);
    }
}
