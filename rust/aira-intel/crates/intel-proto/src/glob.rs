//! Canonical gitignore-style path glob matcher shared by `intel-parse`,
//! `intel-tools`, `intel-verify`, `intel-scout`, and `intel-server`.

/// Normalizes a relative repository path: trims whitespace, converts `\` to `/`,
/// strips leading `./` and duplicate `/`, and drops `.` path segments.
pub fn normalize_rel_path(path: &str) -> String {
    let replaced = path.trim().replace('\\', "/");
    let mut parts = Vec::new();
    for seg in replaced.split('/') {
        if seg.is_empty() || seg == "." {
            continue;
        }
        parts.push(seg);
    }
    parts.join("/")
}

/// Deterministic glob matcher supporting `**`, `*`, `?`, and `[...]` character
/// classes on `/`-separated paths.
///
/// Semantics:
/// - `*` matches zero or more non-`/` characters within a single segment.
/// - `?` matches any single non-`/` character.
/// - `[abc]`, `[0-9]`, `[!a-z]` / `[^a-z]` match single character classes.
/// - Leading or middle `**` matches zero or more path segments (`**/*.py` matches
///   both `root.py` and `a/b/c.py`; `src/**/test_*.py` matches `src/test_foo.py`
///   and `src/a/b/test_foo.py`).
/// - Trailing `prefix/**` matches one or more child segments inside `prefix/`
///   (`services/*/**` matches `services/auth/main.py` and not `services/main.py`).
pub fn glob_matches(pattern: &str, path: &str) -> bool {
    let pat = normalize_rel_path(pattern);
    let path = normalize_rel_path(path);
    if pat.is_empty() {
        return false;
    }

    let pat_segs: Vec<&str> = pat.split('/').collect();
    let path_segs: Vec<&str> = if path.is_empty() {
        Vec::new()
    } else {
        path.split('/').collect()
    };

    let m = pat_segs.len();
    let n = path_segs.len();
    let trailing_globstar_requires_child = m > 1 && pat_segs[m - 1] == "**";

    // Iterative O(m * n) dynamic programming avoids exponential backtracking on
    // patterns with multiple `**` segments.
    let mut next_row = vec![false; n + 1];
    next_row[n] = true;

    for i in (0..m).rev() {
        let mut cur_row = vec![false; n + 1];
        if pat_segs[i] == "**" {
            let is_trailing = i == m - 1 && trailing_globstar_requires_child;
            if is_trailing {
                for cell in cur_row.iter_mut().take(n) {
                    *cell = true;
                }
            } else {
                cur_row[n] = next_row[n];
                for j in (0..n).rev() {
                    cur_row[j] = next_row[j] || cur_row[j + 1];
                }
            }
        } else {
            for j in (0..n).rev() {
                if next_row[j + 1] && match_segment_chars(pat_segs[i], path_segs[j]) {
                    cur_row[j] = true;
                }
            }
        }
        next_row = cur_row;
    }

    next_row[0]
}

fn match_segment_chars(pat: &str, text: &str) -> bool {
    let p: Vec<char> = pat.chars().collect();
    let t: Vec<char> = text.chars().collect();
    let (mut pi, mut ti) = (0usize, 0usize);
    let (mut star_pi, mut star_ti) = (None, 0usize);

    while ti < t.len() {
        if pi < p.len() && p[pi] == '?' {
            pi += 1;
            ti += 1;
        } else if pi < p.len() && p[pi] == '*' {
            star_pi = Some(pi);
            star_ti = ti;
            pi += 1;
        } else if pi < p.len() && p[pi] == '[' {
            if let Some((matched, next_pi)) = match_char_class(&p, pi, t[ti]) {
                if matched {
                    pi = next_pi;
                    ti += 1;
                    continue;
                }
            }
            if let Some(sp) = star_pi {
                star_ti += 1;
                ti = star_ti;
                pi = sp + 1;
            } else {
                return false;
            }
        } else if pi < p.len() && p[pi] == t[ti] {
            pi += 1;
            ti += 1;
        } else if let Some(sp) = star_pi {
            star_ti += 1;
            ti = star_ti;
            pi = sp + 1;
        } else {
            return false;
        }
    }

    while pi < p.len() && p[pi] == '*' {
        pi += 1;
    }
    pi == p.len()
}

fn match_char_class(p: &[char], start: usize, ch: char) -> Option<(bool, usize)> {
    let mut i = start + 1;
    if i >= p.len() {
        return None;
    }
    let negate = p[i] == '!' || p[i] == '^';
    if negate {
        i += 1;
    }
    let mut found = false;
    while i < p.len() && p[i] != ']' {
        if i + 2 < p.len() && p[i + 1] == '-' && p[i + 2] != ']' {
            if ch >= p[i] && ch <= p[i + 2] {
                found = true;
            }
            i += 3;
        } else {
            if ch == p[i] {
                found = true;
            }
            i += 1;
        }
    }
    if i < p.len() && p[i] == ']' {
        Some((if negate { !found } else { found }, i + 1))
    } else {
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn normalize_rel_path_cleans_slashes_and_dot_segments() {
        assert_eq!(normalize_rel_path("./docs/MAP.md"), "docs/MAP.md");
        assert_eq!(
            normalize_rel_path("  src\\a//./b/file.rs "),
            "src/a/b/file.rs"
        );
        assert_eq!(normalize_rel_path("/"), "");
    }

    #[test]
    fn glob_matches_covers_stars_globstars_question_and_classes() {
        assert!(glob_matches("docs/MAP.md", "docs/MAP.md"));
        assert!(glob_matches("docs/MAP.md", "./docs/MAP.md"));
        assert!(!glob_matches("docs/MAP.md", "docs/other.md"));

        assert!(glob_matches("docs/retired/**", "docs/retired/old.md"));
        assert!(glob_matches(
            "docs/retired/**",
            "docs/retired/nested/deep/spec.md"
        ));
        assert!(!glob_matches("docs/retired/**", "docs/retired"));
        assert!(!glob_matches("docs/retired/**", "docs/retired2/old.md"));
        assert!(!glob_matches("docs/retired/**", "docs/active/spec.md"));

        assert!(glob_matches("services/*/**", "services/auth/main.py"));
        assert!(glob_matches("services/*/**", "services/auth/sub/mod.py"));
        assert!(!glob_matches("services/*/**", "services/main.py"));

        assert!(glob_matches("**/*.py", "root.py"));
        assert!(glob_matches("**/*.py", "a/b/c.py"));
        assert!(glob_matches("src/**/test_*.py", "src/test_foo.py"));
        assert!(glob_matches("src/**/test_*.py", "src/a/b/test_foo.py"));
        assert!(glob_matches("*.rs", "lib.rs"));
        assert!(!glob_matches("*.rs", "src/lib.rs"));
        assert!(glob_matches("a?c.rs", "abc.rs"));
        assert!(!glob_matches("a?c.rs", "a/c.rs"));

        assert!(glob_matches("file_[0-9].txt", "file_7.txt"));
        assert!(!glob_matches("file_[0-9].txt", "file_a.txt"));
        assert!(glob_matches("file_[!0-9].txt", "file_a.txt"));
        assert!(!glob_matches("file_[!0-9].txt", "file_7.txt"));

        assert!(glob_matches("**", "any/nested/file.rs"));
        assert!(!glob_matches("", "any.rs"));
    }
}
