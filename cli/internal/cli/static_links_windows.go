package cli

import (
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

func singleStaticLink(file *os.File, _ fs.FileInfo) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info) == nil && info.NumberOfLinks == 1
}
