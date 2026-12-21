//! Verified subtree/flow cheat-sheet cache keyed by `(scope_key, BTreeMap<cited_path, blob_sha>)`.
//!
//! Invariants:
//! - Refuses to store any [`VerifiedBrief`] that did not pass `intel-verify`.
//! - Automatically invalidates an entry on read if ANY cited file's live git blob SHA changes
//!   or disappears from the worktree.

use std::collections::{BTreeMap, HashMap};
use std::fs;
use std::path::Path;
use std::sync::RwLock;

use intel_proto::{
    DraftCitation, DraftEdge, IntelConfig, ResponseStatus, ScoutDraft, ScoutParams,
    VerificationError, VerifiedBrief,
};
use intel_store::{IndexStore, WorktreeScope};
use intel_verify::{normalize_rel_path, resolve_worktree_path, verify_draft, DraftVerifier};
use serde::{Deserialize, Serialize};
use thiserror::Error;

use crate::ScoutEngine;

#[derive(Debug, Error)]
pub enum CacheError {
    #[error("refused to cache unverified brief (status={0:?})")]
    NotVerifiedStatus(ResponseStatus),
    #[error("refused to cache brief that failed intel-verify ({} errors)", .0.len())]
    FailedVerification(Vec<VerificationError>),
    #[error("cited file {0:?} missing or unreadable when computing blob SHA")]
    MissingCitedFile(String),
}

/// Composite cache key matching the exact content revision of every cited file.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
pub struct CacheKey {
    pub scope_key: String,
    pub cited_blobs: BTreeMap<String, String>,
}

#[derive(Debug, Clone)]
struct CachedEntry {
    key: CacheKey,
    brief: VerifiedBrief,
}

/// Thread-safe verified brief cache with content-addressed invalidation.
#[derive(Debug, Default)]
pub struct VerifiedBriefCache {
    entries: RwLock<HashMap<String, CachedEntry>>,
}

impl VerifiedBriefCache {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn len(&self) -> usize {
        self.entries.read().expect("cache lock").len()
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    /// Inserts a brief ONLY if `brief.status == ResponseStatus::Ok` AND re-verifying
    /// it against `intel_verify::verify_draft` succeeds cleanly.
    pub fn insert_verified(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        config: &IntelConfig,
        scope_key: impl Into<String>,
        brief: VerifiedBrief,
        max_tokens: u32,
    ) -> Result<CacheKey, CacheError> {
        if brief.status != ResponseStatus::Ok {
            return Err(CacheError::NotVerifiedStatus(brief.status));
        }

        // Reconstruct ScoutDraft from brief and verify mechanically — impossible
        // to poison the cache with an unverified or forged VerifiedBrief.
        let draft = brief_to_draft(&brief);
        verify_draft(store, scope, config, &draft, max_tokens)
            .map_err(CacheError::FailedVerification)?;

        let worktree_root = Path::new(&scope.worktree_dir);
        let cited_blobs = compute_cited_blobs(worktree_root, &brief)?;
        let key = CacheKey {
            scope_key: scope_key.into(),
            cited_blobs,
        };

        let mut guard = self.entries.write().expect("cache lock");
        guard.insert(
            key.scope_key.clone(),
            CachedEntry {
                key: key.clone(),
                brief,
            },
        );
        Ok(key)
    }

    /// Looks up a cached brief by `scope_key`, automatically evicting and returning `None`
    /// if any cited path's live git blob SHA differs from the cached `BTreeMap`.
    pub fn get(&self, scope: &WorktreeScope, scope_key: &str) -> Option<VerifiedBrief> {
        let entry = {
            let guard = self.entries.read().expect("cache lock");
            guard.get(scope_key).cloned()?
        };

        let worktree_root = Path::new(&scope.worktree_dir);
        let mut still_valid = true;
        for (path, expected_sha) in &entry.key.cited_blobs {
            match file_git_blob_sha(worktree_root, path) {
                Some(live_sha) if &live_sha == expected_sha => {}
                _ => {
                    still_valid = false;
                    break;
                }
            }
        }

        if still_valid {
            Some(entry.brief)
        } else {
            let mut guard = self.entries.write().expect("cache lock");
            // Only remove if unchanged since we read it.
            if guard.get(scope_key).is_some_and(|cur| cur.key == entry.key) {
                guard.remove(scope_key);
            }
            None
        }
    }

    pub fn invalidate(&self, scope_key: &str) -> bool {
        self.entries
            .write()
            .expect("cache lock")
            .remove(scope_key)
            .is_some()
    }
}

/// Target specification for [`warm_cache`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct WarmTarget {
    pub scope_key: String,
    pub question: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scope: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_tokens: Option<u32>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct WarmCacheReport {
    pub attempted: usize,
    pub cached: usize,
    pub skipped_unverified: usize,
    pub errors: Vec<String>,
}

/// Warms a [`VerifiedBriefCache`] by running `engine.scout(...)` over `targets`
/// and storing only briefs that pass mechanical verification (`status == Ok`).
pub fn warm_cache(
    engine: &dyn ScoutEngine,
    cache: &VerifiedBriefCache,
    store: &dyn IndexStore,
    verifier: &dyn DraftVerifier,
    scope: &WorktreeScope,
    config: &IntelConfig,
    targets: &[WarmTarget],
) -> WarmCacheReport {
    let mut report = WarmCacheReport::default();
    for target in targets {
        report.attempted += 1;
        let max_tokens = target.max_tokens.unwrap_or(600);
        let params = ScoutParams {
            question: target.question.clone(),
            scope: target.scope.clone(),
            max_tokens: Some(max_tokens),
            scope_dir: None,
        };
        match engine.scout(store, verifier, scope, &params) {
            Ok(brief) => {
                if brief.status == ResponseStatus::Ok {
                    match cache.insert_verified(
                        store,
                        scope,
                        config,
                        target.scope_key.clone(),
                        brief,
                        max_tokens,
                    ) {
                        Ok(_) => report.cached += 1,
                        Err(err) => {
                            report.skipped_unverified += 1;
                            report.errors.push(format!("{}: {err}", target.scope_key));
                        }
                    }
                } else {
                    report.skipped_unverified += 1;
                }
            }
            Err(err) => {
                report.skipped_unverified += 1;
                report.errors.push(format!("{}: {err}", target.scope_key));
            }
        }
    }
    report
}

pub fn brief_to_draft(brief: &VerifiedBrief) -> ScoutDraft {
    ScoutDraft {
        claims: brief.claims.clone(),
        citations: brief
            .citations
            .iter()
            .map(|c| DraftCitation {
                id: c.id.clone(),
                path: c.path.clone(),
                start_line: c.start_line,
                end_line: c.end_line,
                anchor: c.anchor.clone(),
            })
            .collect(),
        edges: brief
            .edges
            .iter()
            .map(|e| DraftEdge {
                src: e.src.clone(),
                dst: e.dst.clone(),
                kind: e.kind.clone(),
            })
            .collect(),
        ledger_ids: brief.ledger_entries.iter().map(|l| l.id.clone()).collect(),
        test_targets: brief.test_targets.clone(),
        gaps: brief.gaps.clone(),
    }
}

pub fn compute_cited_blobs(
    worktree_root: &Path,
    brief: &VerifiedBrief,
) -> Result<BTreeMap<String, String>, CacheError> {
    let mut map = BTreeMap::new();
    for cit in &brief.citations {
        let norm = normalize_rel_path(&cit.path);
        if let std::collections::btree_map::Entry::Vacant(e) = map.entry(norm) {
            let sha = file_git_blob_sha(worktree_root, e.key())
                .ok_or_else(|| CacheError::MissingCitedFile(e.key().clone()))?;
            e.insert(sha);
        }
    }
    for target in &brief.test_targets {
        let norm = normalize_rel_path(target);
        if let std::collections::btree_map::Entry::Vacant(e) = map.entry(norm) {
            if let Some(sha) = file_git_blob_sha(worktree_root, e.key()) {
                e.insert(sha);
            }
        }
    }
    Ok(map)
}

fn file_git_blob_sha(worktree_root: &Path, rel_path: &str) -> Option<String> {
    let resolved = resolve_worktree_path(worktree_root, rel_path)?;
    let bytes = fs::read(resolved).ok()?;
    Some(git_blob_sha(&bytes))
}

/// Computes the exact git blob SHA-1 (`SHA1("blob <len>\0<bytes>")`) in pure Rust.
pub fn git_blob_sha(content: &[u8]) -> String {
    let header = format!("blob {}\0", content.len());
    let mut data = Vec::with_capacity(header.len() + content.len());
    data.extend_from_slice(header.as_bytes());
    data.extend_from_slice(content);
    let digest = sha1_bytes(&data);
    let mut hex = String::with_capacity(40);
    for b in digest {
        hex.push_str(&format!("{b:02x}"));
    }
    hex
}

/// Minimal RFC 3174 SHA-1 used exclusively for git blob content addressing.
fn sha1_bytes(input: &[u8]) -> [u8; 20] {
    let mut h0: u32 = 0x6745_2301;
    let mut h1: u32 = 0xefcd_ab89;
    let mut h2: u32 = 0x98ba_dcfe;
    let mut h3: u32 = 0x1032_5476;
    let mut h4: u32 = 0xc3d2_e1f0;

    let bit_len = (input.len() as u64).wrapping_mul(8);
    let mut padded = input.to_vec();
    padded.push(0x80);
    while (padded.len() % 64) != 56 {
        padded.push(0);
    }
    padded.extend_from_slice(&bit_len.to_be_bytes());

    let mut w = [0u32; 80];
    for chunk in padded.chunks_exact(64) {
        for (i, word) in w.iter_mut().take(16).enumerate() {
            let j = i * 4;
            *word = u32::from_be_bytes([chunk[j], chunk[j + 1], chunk[j + 2], chunk[j + 3]]);
        }
        for i in 16..80 {
            w[i] = (w[i - 3] ^ w[i - 8] ^ w[i - 14] ^ w[i - 16]).rotate_left(1);
        }

        let (mut a, mut b, mut c, mut d, mut e) = (h0, h1, h2, h3, h4);
        for (i, &wi) in w.iter().enumerate() {
            let (f, k) = match i {
                0..=19 => ((b & c) | ((!b) & d), 0x5a82_7999u32),
                20..=39 => (b ^ c ^ d, 0x6ed9_eba1u32),
                40..=59 => ((b & c) | (b & d) | (c & d), 0x8f1b_bcdc_u32),
                _ => (b ^ c ^ d, 0xca62_c1d6_u32),
            };
            let temp = a
                .rotate_left(5)
                .wrapping_add(f)
                .wrapping_add(e)
                .wrapping_add(k)
                .wrapping_add(wi);
            e = d;
            d = c;
            c = b.rotate_left(30);
            b = a;
            a = temp;
        }

        h0 = h0.wrapping_add(a);
        h1 = h1.wrapping_add(b);
        h2 = h2.wrapping_add(c);
        h3 = h3.wrapping_add(d);
        h4 = h4.wrapping_add(e);
    }

    let mut out = [0u8; 20];
    out[0..4].copy_from_slice(&h0.to_be_bytes());
    out[4..8].copy_from_slice(&h1.to_be_bytes());
    out[8..12].copy_from_slice(&h2.to_be_bytes());
    out[12..16].copy_from_slice(&h3.to_be_bytes());
    out[16..20].copy_from_slice(&h4.to_be_bytes());
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn git_blob_sha_matches_git_hash_object_vectors() {
        // Known git hash-object vectors:
        // empty blob -> e69de29bb2d1d6434b8b29ae775ad8c2e48c5391
        assert_eq!(
            git_blob_sha(b""),
            "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
        );
        // "hello\n" -> ce013625030ba8dba906f756967f9e9ca394464a
        assert_eq!(
            git_blob_sha(b"hello\n"),
            "ce013625030ba8dba906f756967f9e9ca394464a"
        );
    }
}
