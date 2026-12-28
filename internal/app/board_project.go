package app

import (
	"os"
	"path/filepath"
	"strings"

	"aira/internal/domain"
)

// BoardProject names the project that dir belongs to on the message board: the
// slug in the .aira/config at the root of dir's checkout, else the directory name
// of the repository's main worktree, else "". Senders and readers both use it, so
// they agree on the name. A config above the root is ignored: it would give every
// repository beneath it the same name.
//
// It only reads files. The post-turn hook calls it inside a 250 ms budget, which
// a git subprocess on a busy machine can use up.
//
// covers: AIRA-425
func BoardProject(dir string) string {
	root, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	for !isGitCheckout(root) {
		parent := filepath.Dir(root)
		if parent == root {
			return ""
		}
		root = parent
	}
	name := mainWorktreeName(root)
	if config, err := readConfig(filepath.Join(root, ".aira", "config")); err == nil && strings.TrimSpace(config.Project.Slug) != "" {
		name = strings.TrimSpace(config.Project.Slug)
	}
	if domain.ValidateBoardLabel("project", name) != nil {
		return ""
	}
	return name
}

// isGitCheckout reports whether dir has a .git that names a repository: a .git
// file, or a directory with a HEAD. A stray empty .git does not make a project.
func isGitCheckout(dir string) bool {
	path := filepath.Join(dir, ".git")
	info, err := os.Stat(path)
	if err == nil && info.IsDir() {
		_, err = os.Stat(filepath.Join(path, "HEAD"))
	}
	return err == nil
}

// mainWorktreeName follows a linked worktree's .git file to the repository it
// belongs to. Only a linked worktree has a commondir file; the main worktree, a
// submodule and a separate git dir are named by their own directory.
func mainWorktreeName(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, ".git"))
	if err != nil {
		return filepath.Base(root)
	}
	gitDir := absoluteGitPath(root, strings.TrimSpace(strings.TrimPrefix(string(raw), "gitdir:")))
	raw, err = os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return filepath.Base(root)
	}
	common := absoluteGitPath(gitDir, strings.TrimSpace(string(raw)))
	if filepath.Base(common) == ".git" {
		return filepath.Base(filepath.Dir(common))
	}
	return strings.TrimSuffix(filepath.Base(common), ".git")
}
