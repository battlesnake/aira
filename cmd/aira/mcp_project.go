package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"aira/internal/app"
	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
	"aira/internal/store"
)

const mcpOutputCap = 64 * 1024

type cachedMCPScope struct {
	scope       daemon.WorktreeScope
	configPath  string
	configMtime time.Time
	configSize  int64
}

type mcpScopeCache struct {
	mu       sync.RWMutex
	entries  map[string]cachedMCPScope
	discover func(context.Context, string, daemon.Paths) (daemon.WorktreeScope, error)
}

func newMCPScopeCache(discover func(context.Context, string, daemon.Paths) (daemon.WorktreeScope, error)) *mcpScopeCache {
	if discover == nil {
		discover = scopeForCWD
	}
	return &mcpScopeCache{entries: map[string]cachedMCPScope{}, discover: discover}
}

func (c *mcpScopeCache) get(ctx context.Context, scopeDir string, paths daemon.Paths) (daemon.WorktreeScope, error) {
	key, err := filepath.Abs(scopeDir)
	if err != nil {
		return c.discover(ctx, scopeDir, paths)
	}
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if ok {
		if info, statErr := os.Stat(entry.configPath); statErr == nil &&
			info.ModTime().Equal(entry.configMtime) && info.Size() == entry.configSize {
			return entry.scope, nil
		}
	}
	scope, err := c.discover(ctx, scopeDir, paths)
	if err != nil {
		c.invalidate(scopeDir)
		return daemon.WorktreeScope{}, err
	}
	configPath := filepath.Join(scope.Root, ".aira", "config")
	if info, statErr := os.Stat(configPath); statErr == nil {
		c.mu.Lock()
		c.entries[key] = cachedMCPScope{
			scope:       scope,
			configPath:  configPath,
			configMtime: info.ModTime(),
			configSize:  info.Size(),
		}
		c.mu.Unlock()
	}
	return scope, nil
}

func (c *mcpScopeCache) invalidate(scopeDir string) {
	key, err := filepath.Abs(scopeDir)
	if err != nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func runMCPWithDispatcher(ctx context.Context, input io.Reader, output, diagnostics io.Writer, injected Dispatcher) int {
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		return 1
	}
	dispatcher := injected
	if dispatcher == nil {
		production, createErr := newDaemonDispatcher(input, io.Discard, diagnostics, true)
		if createErr != nil {
			return 1
		}
		production.outputCap = mcpOutputCap
		dispatcher = production
	}
	scopeCache := newMCPScopeCache(scopeForCWD)
	server := newMCPServer(nil)
	server.dispatch = func(requestContext context.Context, request core.Request, scopeDirOverride string) core.Response {
		var scope daemon.WorktreeScope
		var scopeErr error
		scopeDir, scopeDirErr := resolveScopeDir(scopeDirOverride)
		if scopeDirErr != nil {
			code := store.ErrorCode(scopeDirErr)
			return core.Response{Code: code, Error: scopeDirErr.Error(), Exit: codes.ExitForCode(code)}
		}
		canonical := core.CanonicalVerb(request.Verb)
		switch {
		case canonical == "init":
			scopeCache.invalidate(scopeDir)
			project, discoverErr := app.DiscoverBootstrap(requestContext, scopeDir)
			if discoverErr != nil {
				scopeErr = discoverErr
			} else {
				scope = bootstrapScope(project, paths)
			}
		case canonical == "eject":
			scopeCache.invalidate(scopeDir)
			scope = daemon.WorktreeScope{}
		case core.IsMsgDaemonVerb(canonical):
			scope = daemon.WorktreeScope{}
		case canonical == "confine-log" || canonical == "confine-input" || canonical == "confine-stats":
			scope = daemon.WorktreeScope{}
			owner, ownerErr := resolveConfineOwner(requestContext, stringRequestArg(request.Args, "owner"))
			if ownerErr != nil {
				scopeErr = fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --owner: %w", ownerErr)
			} else {
				if request.Args == nil {
					request.Args = map[string]any{}
				}
				request.Args["owner"] = owner
			}
		case canonical == "confine-list" || canonical == "confine-kill" || canonical == "confine-front" || canonical == "confine-resize" || canonical == "confine-budget":
			scope = daemon.WorktreeScope{}
			owner, ownerErr := resolveConfineOwner(requestContext, stringRequestArg(request.Args, "owner"))
			if ownerErr != nil {
				scopeErr = fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --owner: %w", ownerErr)
			} else {
				if request.Args == nil {
					request.Args = map[string]any{}
				}
				request.Args["owner"] = owner
				request.Args["slice"] = runner.ResolveConfineSlice(stringRequestArg(request.Args, "slice"))
			}
		default:
			scope, scopeErr = scopeCache.get(requestContext, scopeDir, paths)
		}
		if scopeErr != nil {
			code := store.ErrorCode(scopeErr)
			return core.Response{Code: code, Error: scopeErr.Error(), Exit: codes.ExitForCode(code)}
		}
		if ownerErr := stampWorktreeOwner(requestContext, scope, &request); ownerErr != nil {
			code := store.ErrorCode(ownerErr)
			return core.Response{Code: code, Error: ownerErr.Error(), Exit: codes.ExitForCode(code)}
		}
		if err := refuseAmbiguousImportPath(request, scopeDirOverride); err != nil {
			code := store.ErrorCode(err)
			return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
		}
		if err := prepareImportContent(&request); err != nil {
			code := store.ErrorCode(err)
			return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
		}
		response := dispatcher.Dispatch(requestContext, scope, request)
		if canonical == "init" {
			scopeCache.invalidate(scopeDir)
			relativiseInitResponse(&response, scopeDir)
		}
		return response
	}
	if err := server.Serve(ctx, input, output, diagnostics); err != nil {
		return 1
	}
	return 0
}

func stringRequestArg(args map[string]any, name string) string {
	value, _ := args[name].(string)
	return value
}
