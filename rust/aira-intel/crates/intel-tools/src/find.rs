//! `inspect --op find`: symbols by a part of their name, and strings in the source.
//! covers: AIRA-430

use std::collections::{BTreeMap, BTreeSet};
use std::path::Path;

use globset::{GlobBuilder, GlobMatcher};
use intel_proto::{is_denied_secret_path, redact_as, InspectParams, SymbolRecord, TextKind};
use intel_store::{check_deadline, within_deadline_ms, StoreError};
use regex::{Regex, RegexBuilder};

use crate::outline::{first_fitting, rank, Cut};
use crate::resolve::{is_test_symbol, name_in_file, place, Names, Part};
use crate::util::{compact_one_line_preview, read_redacted_slice, run_command_with_timeout};
use crate::ToolError;

const MAX_LINE_CHARS: usize = 120;
const GIT_GREP_TIMEOUT_MS: u64 = 10_000;
/// The least a hit costs, without and with its source line. Nothing is read for hits that
/// cannot be listed.
const HIT_TOKENS: u32 = 4;
const HIT_WITH_SOURCE_TOKENS: u32 = 16;

/// Where to look: everywhere, or in one file, directory or glob.
struct Place {
    /// The directory that holds all of it.
    dir: String,
    /// `None` if it is the whole directory.
    only: Option<GlobMatcher>,
    pathspec: String,
}

impl Place {
    fn of(names: &Names, path: Option<&str>) -> Result<Self, ToolError> {
        let path = path.map(str::trim).unwrap_or_default();
        let path = path.strip_prefix("./").unwrap_or(path);
        let parent = |path: &str| path.rsplit_once('/').map_or("", |(dir, _)| dir).to_string();
        if path.is_empty() {
            return Ok(Self {
                dir: String::new(),
                only: None,
                pathspec: ":/".to_string(),
            });
        }
        let literal = path.find(['*', '?', '[', '{']).unwrap_or(path.len());
        if literal == path.len() {
            let found = names.resolve(path)?;
            return Ok(match found.part {
                Part::Directory if found.path.is_empty() => Self::of(names, None)?,
                Part::Directory => Self {
                    dir: found.path.clone(),
                    only: None,
                    pathspec: format!(":(top,literal){}", found.path),
                },
                Part::File => Self {
                    dir: parent(&found.path),
                    only: Some(glob(&globset::escape(&found.path))?),
                    pathspec: format!(":(top,literal){}", found.path),
                },
                Part::Lines(..) | Part::Symbol => {
                    return Err(ToolError::InvalidArgument(format!(
                        "`path` must be a file, a directory or a glob, not `{path}`"
                    )));
                }
            });
        }
        // The directory that a glob begins with is checked like any other path.
        let (dir, rest) = path.split_at(path[..literal].rfind('/').unwrap_or(0));
        if (dir.is_empty() && rest.starts_with('/')) || rest.split('/').any(|part| part == "..") {
            return Err(ToolError::InvalidArgument(format!(
                "`path` must be in the worktree, not `{path}`"
            )));
        }
        let dir = match dir {
            "" => String::new(),
            dir => names.directory(dir)?,
        };
        let pattern = match dir.as_str() {
            "" => rest.trim_start_matches('/').to_string(),
            dir => format!("{}{rest}", globset::escape(dir)),
        };
        Ok(Self {
            only: Some(glob(&pattern)?),
            pathspec: match dir.as_str() {
                "" => ":/".to_string(),
                dir => format!(":(top,literal){dir}"),
            },
            dir,
        })
    }

    fn holds(&self, path: &str) -> bool {
        self.only.as_ref().is_none_or(|glob| glob.is_match(path))
    }
}

fn glob(pattern: &str) -> Result<GlobMatcher, ToolError> {
    let glob = GlobBuilder::new(pattern).literal_separator(false).build();
    let glob = glob.map_err(|e| ToolError::InvalidArgument(format!("`path`: {e}")))?;
    Ok(glob.compile_matcher())
}

/// Each a place and its source line.
struct Hits {
    /// No more than a budget can hold.
    listed: Vec<(String, String)>,
    all: usize,
    late: bool,
}

/// The hits for `params.target`, the best first, each `path:line kind name | source line`.
/// A pattern in quotes is a string of the source; any other is a regular expression over names.
/// The number is that of all hits.
pub fn find(
    names: &Names,
    params: &InspectParams,
    tokens: u32,
    warnings: &mut Vec<String>,
) -> Result<(Vec<String>, usize, Cut), ToolError> {
    let pattern = params.target.trim();
    let place = Place::of(names, params.path.as_deref())?;
    let quoted = ['"', '\''].into_iter().find_map(|quote| {
        let inner = pattern.strip_prefix(quote)?.strip_suffix(quote)?;
        (!inner.is_empty()).then_some(inner)
    });
    let hits = match quoted {
        Some(_) if params.kinds.is_some() => {
            return Err(ToolError::InvalidArgument(
                "`kind` selects symbols; a quoted pattern finds strings".to_string(),
            ));
        }
        // Git would read each line as a pattern of its own.
        Some(text) if text.contains(['\n', '\0']) => {
            return Err(ToolError::InvalidArgument(
                "a quoted pattern must be one line".to_string(),
            ));
        }
        Some(text) => strings(names, &place, text, tokens, warnings)?,
        None => symbols(names, &place, pattern, params, tokens)?,
    };
    if hits.all == 0 {
        warnings.push(match quoted {
            Some(text) => format!("no quoted string {text:?} in the source"),
            None => "no symbol has such a name; put the pattern in quotes to find a string".into(),
        });
    }
    let (matches, form) = first_fitting(tokens, 3, |form| {
        let with_source = |(place, source): &(String, String)| {
            let source = compact_one_line_preview(source, [MAX_LINE_CHARS, 60, 0][form]);
            match source.as_str() {
                "" => place.clone(),
                source => format!("{place} | {source}"),
            }
        };
        hits.listed.iter().map(with_source).collect()
    });
    if form > 0 {
        let what = ["", "cut to 60 characters", "left out"][form];
        warnings.push(format!("the source lines are {what} to fit budget_tokens"));
    }
    Ok((matches, hits.all, hits.late || form > 0))
}

/// The symbols whose name or qualified name matches: production before tests, then the name
/// itself, names that begin with it, names with it, and symbols inside of one with it.
fn symbols(
    names: &Names,
    place_: &Place,
    pattern: &str,
    params: &InspectParams,
    tokens: u32,
) -> Result<Hits, ToolError> {
    let regex = RegexBuilder::new(pattern).case_insensitive(true).build();
    let regex: Regex = regex.map_err(|e| ToolError::InvalidArgument(format!("`target`: {e}")))?;
    let keep = |name: &str| regex.is_match(name);
    let mut found = names
        .store
        .symbols_matching(names.scope, &place_.dir, &keep)?;
    found.retain(|sym| {
        let kinds = params.kinds.as_ref();
        kinds.is_none_or(|kinds| kinds.contains(&sym.kind))
            && place_.holds(&sym.file)
            && !names.is_excluded(&sym.file)
            && (keep(&sym.name) || keep(name_in_file(sym)))
    });
    let closeness = |sym: &SymbolRecord| match regex.find(&sym.name) {
        Some(m) if m.range() == (0..sym.name.len()) => 0,
        Some(m) if m.start() == 0 => 1,
        Some(_) => 2,
        None => 3,
    };
    found.sort_by_cached_key(|s| {
        (
            is_test_symbol(s),
            closeness(s),
            s.file.clone(),
            s.start_line,
        )
    });
    let all = found.len();
    found.truncate((tokens / HIT_TOKENS) as usize);
    let hit = |sym: &SymbolRecord| {
        let signature = sym.signature.as_deref().unwrap_or_default();
        let line = signature.lines().find(|l| !l.trim().is_empty());
        let line = line.unwrap_or_default();
        (
            place(sym),
            redact_as(line, TextKind::from_path(&sym.file)).text,
        )
    };
    Ok(Hits {
        listed: found.iter().map(hit).collect(),
        all,
        late: false,
    })
}

/// The lines with `text` as a whole string in quotes, which is also how the keys of JSON and
/// dictionaries look, or as the name in a Go struct tag; with the symbol around them.
fn strings(
    names: &Names,
    place: &Place,
    text: &str,
    tokens: u32,
    warnings: &mut Vec<String>,
) -> Result<Hits, ToolError> {
    let forms = [
        format!("\"{text}\""),
        format!("'{text}'"),
        format!(":\"{text},"),
    ];
    let mut argv: Vec<String> = ["git", "grep", "-z", "-n", "-o", "-I", "-F", "--untracked"]
        .map(String::from)
        .into();
    argv.extend(
        forms
            .iter()
            .flat_map(|form| ["-e".to_string(), form.clone()]),
    );
    argv.extend(["--".to_string(), place.pathspec.clone()]);
    // Only to save time: 1 to 2 s instead of 8 to 9 s in fastest-ee, which excludes large
    // directories. The filter below is what keeps excluded files out: git gets only some globs.
    argv.extend(names.excluding_pathspecs());
    let worktree = Path::new(&names.scope.worktree_dir);
    let limit = within_deadline_ms(GIT_GREP_TIMEOUT_MS);
    let out = run_command_with_timeout(&argv, worktree, None, limit)?;
    check_deadline()?;
    if out.timed_out || !matches!(out.status_code, Some(0 | 1)) {
        let why = String::from_utf8_lossy(&out.stderr);
        let why = compact_one_line_preview(&why, 200);
        return Err(ToolError::Store(StoreError::Backend(format!(
            "git grep failed: {why}"
        ))));
    }

    let mut lines: BTreeSet<(u8, String, u32)> = BTreeSet::new();
    for hit in String::from_utf8_lossy(&out.stdout).lines() {
        let mut fields = hit.split('\0');
        let (Some(path), Some(line)) = (fields.next(), fields.next()) else {
            continue;
        };
        // Older versions of git put a colon after the line number.
        let Ok(line) = line.split(':').next().unwrap_or_default().parse() else {
            continue;
        };
        if place.holds(path) && !names.is_excluded(path) && !is_denied_secret_path(Path::new(path))
        {
            lines.insert((rank(path), path.to_string(), line));
        }
    }

    let mut in_file: BTreeMap<String, Vec<SymbolRecord>> = BTreeMap::new();
    let (mut listed, all) = (Vec::new(), lines.len());
    let mut late = false;
    let no_source = all > (tokens / HIT_WITH_SOURCE_TOKENS) as usize;
    if no_source {
        warnings.push(format!(
            "{} hits: the source lines are left out",
            lines.len()
        ));
    }
    for (_, path, line) in lines.into_iter().take((tokens / HIT_TOKENS) as usize) {
        late = late || check_deadline().is_err();
        if late {
            listed.push((format!("{path}:{line} string"), String::new()));
            continue;
        }
        if !in_file.contains_key(&path) {
            let symbols = names.store.symbols_in_file(names.scope, &path)?;
            in_file.insert(path.clone(), symbols);
        }
        let around = in_file[&path]
            .iter()
            .filter(|s| (s.start_line..=s.end_line).contains(&line));
        let around = around.min_by_key(|s| s.end_line - s.start_line);
        let source = if no_source {
            String::new()
        } else {
            read_redacted_slice(names.store, names.scope, &path, line, line, None)
                .map(|slice| slice.content)
                .unwrap_or_default()
        };
        let at = forms.iter().find_map(|form| source.find(form)).unwrap_or(0);
        let place = match around {
            Some(sym) => format!("{path}:{line} string in {}", name_in_file(sym)),
            None => format!("{path}:{line} string"),
        };
        listed.push((place, from_near(&source, at).to_string()));
    }
    if late {
        warnings.push("the request deadline passed; some source lines are missing".to_string());
    }
    let late = late || no_source;
    Ok(Hits { listed, all, late })
}

/// The rest of a long line from shortly before byte `at`.
fn from_near(line: &str, at: usize) -> &str {
    if line.len() <= MAX_LINE_CHARS {
        return line;
    }
    let from = at.saturating_sub(40);
    let from = (from..=at).find(|i| line.is_char_boundary(*i)).unwrap_or(0);
    &line[from..]
}
