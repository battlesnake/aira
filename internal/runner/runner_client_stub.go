//go:build !linux

package runner

type Runner struct{}

func New(_ Config) (*Runner, error) {
	return &Runner{}, nil
}
