package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/v0dol4zik/ratbox/internal/model"
)

// CheckNodes validates imported outbound options without starting listeners.
// Keep offline imports available when no core is installed. Explicit binary
// overrides must work. The core's parser errors may include credentials.
func CheckNodes(parent context.Context, binary string, nodes []*model.Node) error {
	path, err := ResolveBinaryPath(binary)
	if err != nil {
		if binary == "" {
			return parent.Err()
		}
		return errors.New("configured core unavailable")
	}
	dir, err := os.MkdirTemp("", "ratbox-check-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	batch := make([]*model.Node, len(nodes))
	for i, n := range nodes {
		if n == nil {
			return errors.New("invalid outbound configuration")
		}
		batch[i] = &model.Node{Tag: fmt.Sprintf("node-%d", i), Outbound: n.Outbound}
	}
	data, err := BuildConfig(StartOptions{Nodes: batch, ServicePort: 12335}, 12334, "127.0.0.1:12336", "check", dir)
	if err != nil {
		return errors.New("invalid outbound configuration")
	}
	cfg := filepath.Join(dir, "check.json")
	if err := os.WriteFile(cfg, data, 0600); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "check", "-c", cfg)
	cmd.Dir = dir
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("sing-box rejected the imported configuration")
	}
	return nil
}
