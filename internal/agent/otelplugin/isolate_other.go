//go:build !linux

package otelplugin

import (
	"errors"
	"os"
	"os/exec"

	"github.com/evumi/berth/internal/agentpb"
)

func isolatedCommand(string, *os.File, *os.File, *agentpb.SetOtelPlugin) (*exec.Cmd, func(), error) {
	return nil, func() {}, errors.New("OTel isolation requires Linux")
}
