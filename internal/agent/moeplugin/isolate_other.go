//go:build !linux

package moeplugin

import (
	"errors"
	"os"
	"os/exec"

	"github.com/evumi/berth/internal/agentpb"
)

func isolatedCommand(string, *os.File, *agentpb.SetMoePlugin) (*exec.Cmd, error) {
	return nil, errors.New("Moe isolation requires Linux")
}
