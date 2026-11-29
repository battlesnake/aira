//go:build linux

package runner

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

const arbitrationWaitFloor = 250 * time.Millisecond

// Runner carries client-side memory admission configuration and test seams
// shared by confine and admission unit tests.
type Runner struct {
	memorySlice      string
	memoryReserve    int64
	admissionMaxWait time.Duration
	pollInterval     time.Duration
	clock            Clock
	sliceMemory      func(path string) (cur, max int64, ok bool, reason string)
	diagnostics      io.Writer
	admitSocketPath  string
	admitDialFn      func(context.Context, string) (net.Conn, error)
}

func New(cfg Config) (*Runner, error) {
	if cfg.AdmissionMaxWait == 0 {
		cfg.AdmissionMaxWait = 30 * time.Minute
	}
	if cfg.AdmissionMaxWait <= 0 {
		return nil, &LaunchError{"E_CONFIG_INVALID", errors.New("admission max wait must be positive")}
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 2 * time.Second
	}
	if cfg.PollInterval <= 0 {
		return nil, &LaunchError{"E_CONFIG_INVALID", errors.New("admission poll interval must be positive")}
	}
	if cfg.MemoryReserve < 0 || ((strings.TrimSpace(cfg.MemorySlice) == "") != (cfg.MemoryReserve == 0)) {
		return nil, &LaunchError{"E_CONFIG_INVALID", errors.New("memory slice and positive reserve must be configured together")}
	}
	if cfg.Clock == nil {
		cfg.Clock = systemClock{}
	}
	if cfg.sliceMemoryFn == nil {
		cfg.sliceMemoryFn = readSliceMemory
	}
	return &Runner{
		memorySlice:      strings.TrimSpace(cfg.MemorySlice),
		memoryReserve:    cfg.MemoryReserve,
		admissionMaxWait: cfg.AdmissionMaxWait,
		pollInterval:     cfg.PollInterval,
		clock:            cfg.Clock,
		sliceMemory:      cfg.sliceMemoryFn,
		diagnostics:      cfg.Diagnostics,
	}, nil
}

func closeOutputFiles(files map[string]*os.File) {
	seen := make(map[*os.File]struct{}, len(files))
	for _, file := range files {
		if file == nil {
			continue
		}
		if _, ok := seen[file]; ok {
			continue
		}
		seen[file] = struct{}{}
		_ = file.Close()
	}
}
