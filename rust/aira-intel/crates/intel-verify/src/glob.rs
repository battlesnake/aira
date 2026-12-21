//! Lightweight gitignore-style glob matcher for document weight & scope rules.

/// Normalizes a relative repository path: strips leading `./`, collapses duplicate `/`,
/// and converts `\` to `/`.
pub fn normalize_rel_path(path: &str) -> String {
    let replaced = path.replace('\\', "/");
    let mut parts = Vec::new();
    for seg in replaced.split('/') {
        if seg.is_empty() || seg == "." {
            continue;
        }
        parts.push(seg);
    }
    parts.join("/")
}

/// Matches a normalized relative path against a glob supporting `*`, `**`, and `?`.
///
/// - `*` matches zero or more non-`/` characters.
/// - `?` matches any single non-`/` character.
/// - `**` matches zero or more path segments (including `/`).
pub fn glob_matches(pattern: &str, path: &str) -> bool {
    let pat = normalize_rel_path(pattern);
    let path = normalize_rel_path(path);
    if pat.is_empty() {
        return false;
    }
    let pat_segs: Vec<&str> = pat.split('/').collect();
    let path_segs: Vec<&str> = path.split('/').collect();
    match_segments(&pat_segs, &path_segs)
}

fn match_segments(pat: &[&str], path: &[&str]) -> bool {
    let mut pi = 0usize;
    let mut si = 0usize;
    let mut star_pi: Option<usize> = None;
    let mut star_si: usize = 0;

    while si < path.len() {
        if pi < pat.len() && pat[pi] == "**" {
            // Skip consecutive `**`
            while pi < pat.len() && pat[pi] == "**" {
                pi += 1;
            }
            if pi == pat.len() {
                return true;
            }
            star_pi = Some(pi);
            star_si = si;
        } else if pi < pat.len() && match_segment_chars(pat[pi], path[si]) {
            pi += 1;
            si += 1;
        } else if let Some(sp) = star_pi {
            star_si += 1;
            si = star_si;
            pi = sp;
        } else {
            return false;
        }
    }

    while pi < pat.len() && pat[pi] == "**" {
        pi += 1;
    }
    pi == pat.len()
}

fn match_segment_chars(pat: &str, text: &str) -> bool {
    let p: Vec<char> = pat.chars().collect();
    let t: Vec<char> = text.chars().collect();
    let mut pi = 0usize;
    let mut ti = 0usize;
    let mut star_pi: Option<usize> = None;
    let mut star_ti: usize = 0;

    while ti < t.len() {
        if pi < p.len() && (p[pi] == '?' || p[pi] == t[ti]) {
            pi += 1;
            ti += 1;
        } else if pi < p.len() && p[pi] == '*' {
            star_pi = Some(pi);
            pi += 1;
            star_ti = ti;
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn matches_double_star_and_single_star() {
        assert!(glob_matches("docs/retired/**", "docs/retired/old.md"));
        assert!(glob_matches(
            "docs/retired/**",
            "docs/retired/nested/deep/spec.md"
        ));
        assert!(!glob_matches("docs/retired/**", "docs/active/spec.md"));
        assert!(glob_matches("services/*/**", "services/auth/src/lib.rs"));
        assert!(glob_matches("docs/MAP.md", "./docs/MAP.md"));
        assert!(glob_matches("*.rs", "lib.rs"));
        assert!(!glob_matches("*.rs", "src/lib.rs"));
        assert!(glob_matches("src/**/test_*.py", "src/a/b/test_foo.py"));
        assert!(glob_matches("src/**/test_*.py", "src/test_foo.py"));
    }
}
