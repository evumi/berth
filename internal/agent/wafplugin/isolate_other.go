//go:build !linux

package wafplugin

import (
	"errors"
	"os"
	"os/exec"

	"github.com/evumi/berth/internal/agentpb"
)

func isolatedCommand(string, *os.File, *agentpb.SetWAFPlugin) (*exec.Cmd, error) {
	return nil, errors.New("WAF isolation requires Linux")
}
