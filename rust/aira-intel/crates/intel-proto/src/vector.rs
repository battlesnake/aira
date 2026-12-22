//! Canonical IEEE 754 binary16 (`f16`) encoding/decoding and cosine similarity
//! helpers shared by `intel-store` and `intel-scout`.

/// Converts an `f32` to IEEE 754 binary16 (`u16` bits) using round-to-nearest-even.
pub fn f32_to_f16(val: f32) -> u16 {
    let bits = val.to_bits();
    let sign = ((bits >> 16) & 0x8000) as u16;
    let exp = ((bits >> 23) & 0xff) as i32;
    let mant = bits & 0x007f_ffff;

    if exp == 0xff {
        // Infinity or NaN (preserve quiet NaN payload non-zero)
        return if mant == 0 {
            sign | 0x7c00
        } else {
            sign | 0x7e00 | ((mant >> 13) as u16)
        };
    }

    let unbiased = exp - 127;
    if unbiased > 15 {
        return sign | 0x7c00; // overflow -> +/-Inf
    }
    if unbiased < -24 {
        return sign; // underflow -> +/-0.0
    }
    if unbiased < -14 {
        // Subnormal f16 with round-to-nearest-even
        let full_mant = mant | 0x0080_0000;
        let shift = (-14 - unbiased) as u32 + 13;
        let mut sub = full_mant >> shift;
        let half = 1u32 << (shift - 1);
        let rem = full_mant & ((1u32 << shift) - 1);
        if rem > half || (rem == half && (sub & 1) != 0) {
            sub += 1;
        }
        return sign | (sub as u16);
    }

    let f16_exp = ((unbiased + 15) as u16) << 10;
    let f16_mant = (mant >> 13) as u16;
    let round_bit = (mant >> 12) & 1;
    let sticky = mant & 0x0fff;
    let mut res = sign | f16_exp | f16_mant;
    if round_bit != 0 && (sticky != 0 || (f16_mant & 1) != 0) {
        res = res.wrapping_add(1);
    }
    res
}

/// Converts IEEE 754 binary16 (`u16` bits) back to `f32`.
pub fn f16_to_f32(bits: u16) -> f32 {
    let sign = u32::from(bits & 0x8000) << 16;
    let exp = u32::from((bits >> 10) & 0x1f);
    let mant = u32::from(bits & 0x03ff);

    if exp == 0 {
        if mant == 0 {
            return f32::from_bits(sign);
        }
        // Subnormal
        let mut m = mant;
        let mut e: i32 = -14;
        while (m & 0x0400) == 0 {
            m <<= 1;
            e -= 1;
        }
        m &= 0x03ff;
        let f32_exp = ((e + 127) as u32) << 23;
        return f32::from_bits(sign | f32_exp | (m << 13));
    }
    if exp == 0x1f {
        return f32::from_bits(sign | 0x7f80_0000 | (mant << 13));
    }
    let f32_exp = (exp + 112) << 23;
    f32::from_bits(sign | f32_exp | (mant << 13))
}

/// Encodes an `f32` vector as packed little-endian IEEE 754 `f16` bytes.
pub fn encode_f16_le(vec: &[f32]) -> Vec<u8> {
    let mut out = Vec::with_capacity(vec.len() * 2);
    for &v in vec {
        out.extend_from_slice(&f32_to_f16(v).to_le_bytes());
    }
    out
}

/// Decodes packed little-endian IEEE 754 `f16` bytes into `Vec<f32>`.
pub fn decode_f16_le(bytes: &[u8]) -> Vec<f32> {
    bytes
        .chunks_exact(2)
        .map(|c| f16_to_f32(u16::from_le_bytes([c[0], c[1]])))
        .collect()
}

/// Computes cosine similarity between two equal-length `f32` vectors using `f64`
/// accumulation. Returns `0.0` on empty, length-mismatched, zero-norm, or non-finite inputs.
pub fn cosine_similarity(a: &[f32], b: &[f32]) -> f32 {
    if a.is_empty() || a.len() != b.len() {
        return 0.0;
    }
    let mut dot = 0.0f64;
    let mut norm_a = 0.0f64;
    let mut norm_b = 0.0f64;
    for (&x, &y) in a.iter().zip(b.iter()) {
        let xf = f64::from(x);
        let yf = f64::from(y);
        dot += xf * yf;
        norm_a += xf * xf;
        norm_b += yf * yf;
    }
    let denom = norm_a.sqrt() * norm_b.sqrt();
    if denom == 0.0 || !denom.is_finite() || !dot.is_finite() {
        0.0
    } else {
        (dot / denom) as f32
    }
}

/// Computes cosine similarity directly between two equal-length `f16` bit-vectors.
pub fn cosine_similarity_f16(a: &[u16], b: &[u16]) -> f32 {
    if a.is_empty() || a.len() != b.len() {
        return 0.0;
    }
    let mut dot = 0.0f64;
    let mut norm_a = 0.0f64;
    let mut norm_b = 0.0f64;
    for (&x, &y) in a.iter().zip(b.iter()) {
        let xf = f64::from(f16_to_f32(x));
        let yf = f64::from(f16_to_f32(y));
        dot += xf * yf;
        norm_a += xf * xf;
        norm_b += yf * yf;
    }
    let denom = norm_a.sqrt() * norm_b.sqrt();
    if denom == 0.0 || !denom.is_finite() || !dot.is_finite() {
        0.0
    } else {
        (dot / denom) as f32
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn f16_roundtrip_handles_normals_subnormals_specials() {
        for &v in &[0.0f32, -0.0, 1.0, -1.0, 0.5, -0.25, 3.5, 65504.0, -65504.0] {
            let h = f32_to_f16(v);
            let back = f16_to_f32(h);
            assert_eq!(back.to_bits(), v.to_bits(), "exact f16 roundtrip for {v}");
        }

        // Subnormal positive value (~2^-20)
        let sub = 2.0f32.powi(-20);
        let h_sub = f32_to_f16(sub);
        assert_eq!(h_sub & 0x7c00, 0); // exponent == 0 (subnormal)
        assert_ne!(h_sub & 0x03ff, 0);
        assert!((f16_to_f32(h_sub) - sub).abs() < 1e-7);

        // Overflow -> +/-Inf
        assert!(f16_to_f32(f32_to_f16(100_000.0)).is_infinite());
        assert!(f16_to_f32(f32_to_f16(-100_000.0)).is_infinite());
        assert!(f16_to_f32(f32_to_f16(-100_000.0)).is_sign_negative());

        // Underflow -> +/-0
        assert_eq!(f16_to_f32(f32_to_f16(1e-12)), 0.0);
        assert!(f16_to_f32(f32_to_f16(-1e-12)).is_sign_negative());

        // Inf & NaN
        assert!(f16_to_f32(f32_to_f16(f32::INFINITY)).is_infinite());
        assert!(f16_to_f32(f32_to_f16(f32::NEG_INFINITY)).is_infinite());
        assert!(f16_to_f32(f32_to_f16(f32::NAN)).is_nan());
    }

    #[test]
    fn encode_and_decode_f16_le_roundtrip() {
        let input = vec![0.0, 0.25, -0.5, 0.75, 1.0, -2.5];
        let bytes = encode_f16_le(&input);
        assert_eq!(bytes.len(), input.len() * 2);
        let decoded = decode_f16_le(&bytes);
        assert_eq!(decoded, input);

        // Trailing odd byte is ignored safely
        let mut odd = bytes.clone();
        odd.push(0xff);
        assert_eq!(decode_f16_le(&odd), input);
    }

    #[test]
    fn cosine_similarity_handles_normal_and_edge_cases() {
        assert!((cosine_similarity(&[1.0, 0.0], &[1.0, 0.0]) - 1.0).abs() < 1e-6);
        assert!((cosine_similarity(&[1.0, 0.0], &[0.0, 1.0])).abs() < 1e-6);
        assert!((cosine_similarity(&[1.0, 2.0], &[-2.0, -4.0]) + 1.0).abs() < 1e-6);
        assert_eq!(cosine_similarity(&[], &[]), 0.0);
        assert_eq!(cosine_similarity(&[1.0], &[1.0, 2.0]), 0.0);
        assert_eq!(cosine_similarity(&[0.0, 0.0], &[1.0, 0.0]), 0.0);
        assert_eq!(cosine_similarity(&[f32::NAN], &[1.0]), 0.0);

        let a_f16: Vec<u16> = [1.0f32, 2.0, 3.0].into_iter().map(f32_to_f16).collect();
        let b_f16: Vec<u16> = [2.0f32, 4.0, 6.0].into_iter().map(f32_to_f16).collect();
        assert!((cosine_similarity_f16(&a_f16, &b_f16) - 1.0).abs() < 1e-3);
    }
}
