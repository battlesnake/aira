//! Extension- and config-driven registry dispatching to [`LanguageExtractor`]s.

use std::collections::{HashMap, HashSet};
use std::path::Path;

use intel_proto::IntelConfig;

use crate::treesitter::{SupportedLanguage, TreeSitterExtractor};
use crate::{LanguageExtractor, ParseError, ParsedFile};

/// Registry of native [`LanguageExtractor`] implementations dispatched by file
/// extension or language name, respecting `IntelConfig::languages` and
/// `IntelConfig::citations`.
pub struct ParserRegistry {
    extractors: Vec<Box<dyn LanguageExtractor>>,
    by_ext: HashMap<String, usize>,
    by_lang: HashMap<String, usize>,
}

impl Default for ParserRegistry {
    fn default() -> Self {
        Self::new()
    }
}

impl std::fmt::Debug for ParserRegistry {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ParserRegistry")
            .field("languages", &self.supported_languages())
            .finish()
    }
}

impl ParserRegistry {
    /// Creates a registry with all built-in tree-sitter extractors and default citation regexes.
    pub fn new() -> Self {
        Self::from_config(&IntelConfig::default()).expect("default intel config is valid")
    }

    /// Creates a registry filtered by `config.languages` (if non-empty) and
    /// configured with `config.citations`.
    pub fn from_config(config: &IntelConfig) -> Result<Self, ParseError> {
        let allowed: Option<HashSet<String>> = if config.languages.is_empty() {
            None
        } else {
            Some(
                config
                    .languages
                    .iter()
                    .map(|s| normalize_lang_alias(s))
                    .collect(),
            )
        };

        let mut registry = Self {
            extractors: Vec::new(),
            by_ext: HashMap::new(),
            by_lang: HashMap::new(),
        };

        for lang in [
            SupportedLanguage::Python,
            SupportedLanguage::JavaScript,
            SupportedLanguage::TypeScript,
            SupportedLanguage::Tsx,
            SupportedLanguage::Rust,
            SupportedLanguage::Go,
            SupportedLanguage::C,
        ] {
            if let Some(ref set) = allowed {
                if !set.contains(lang.name()) {
                    continue;
                }
            }
            let extractor = TreeSitterExtractor::with_citations(lang, &config.citations)?;
            registry.register(Box::new(extractor));
        }

        Ok(registry)
    }

    /// Registers an additional or custom [`LanguageExtractor`].
    pub fn register(&mut self, extractor: Box<dyn LanguageExtractor>) {
        let idx = self.extractors.len();
        let lang = extractor.language().to_ascii_lowercase();
        self.by_lang.entry(lang).or_insert(idx);
        for ext in extractor.extensions() {
            self.by_ext.insert(ext.to_ascii_lowercase(), idx);
        }
        self.extractors.push(extractor);
    }

    /// Returns the matching extractor for `path`'s file extension, if any.
    pub fn extractor_for_path(&self, path: &str) -> Option<&dyn LanguageExtractor> {
        let ext = Path::new(path)
            .extension()
            .and_then(|e| e.to_str())?
            .to_ascii_lowercase();
        let &idx = self.by_ext.get(&ext)?;
        self.extractors.get(idx).map(|b| b.as_ref())
    }

    /// Returns the matching extractor for a language name (e.g. `"python"`, `"ts"`).
    pub fn extractor_for_language(&self, language: &str) -> Option<&dyn LanguageExtractor> {
        let key = normalize_lang_alias(language);
        let &idx = self.by_lang.get(&key)?;
        self.extractors.get(idx).map(|b| b.as_ref())
    }

    /// Parses a source file by dispatching on its file extension.
    pub fn parse_file(
        &self,
        path: &str,
        source: &str,
        blob_sha: Option<&str>,
    ) -> Result<ParsedFile, ParseError> {
        let Some(extractor) = self.extractor_for_path(path) else {
            return Err(ParseError::UnsupportedLanguage(path.to_string()));
        };
        extractor.parse_source(path, source, blob_sha)
    }

    /// Returns true if `path` has a registered language extractor.
    pub fn supports_path(&self, path: &str) -> bool {
        self.extractor_for_path(path).is_some()
    }

    /// The file extensions of all languages, sorted.
    pub fn extensions(&self) -> Vec<&str> {
        let mut own: Vec<&str> = self.by_ext.keys().map(String::as_str).collect();
        own.sort_unstable();
        own
    }

    /// Returns the deduplicated list of registered language names.
    pub fn supported_languages(&self) -> Vec<&'static str> {
        let mut seen = HashSet::new();
        let mut out = Vec::new();
        for ex in &self.extractors {
            if seen.insert(ex.language()) {
                out.push(ex.language());
            }
        }
        out
    }
}

fn normalize_lang_alias(raw: &str) -> String {
    match raw.trim().to_ascii_lowercase().as_str() {
        "py" | "python" => "python",
        "js" | "javascript" | "jsx" => "javascript",
        "ts" | "typescript" | "tsx" => "typescript",
        "rs" | "rust" => "rust",
        "go" | "golang" => "go",
        "c" => "c",
        other => return other.to_string(),
    }
    .to_string()
}
