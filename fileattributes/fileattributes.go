// Package fileattributes gives a file in a tree its owner, mode, and capability.
package fileattributes

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// Set gives the entry its attributes. Only root sets owners and capabilities, and a link takes its owner alone.
func Set(root *os.Root, name string, ownerUser, ownerGroup int, mode fs.FileMode, capability []byte) error {
	privileged := os.Geteuid() == 0
	if privileged {
		if err := root.Lchown(name, ownerUser, ownerGroup); err != nil {
			return err
		}
	}
	if mode&fs.ModeSymlink != 0 {
		return nil
	}
	if err := root.Chmod(name, mode&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
		return err
	}
	if !privileged || capability == nil {
		return nil
	}
	// A change of owner clears a file capability, so the capability comes last.
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	return syscall.Setxattr(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), "security.capability", capability, 0)
}
