package local

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// TrustedSystemPATH is the fixed system executable search path used for
// trusted local tooling such as git without consulting ambient PATH.
const TrustedSystemPATH = "/usr/local/bin:/usr/bin:/bin"

// ResolveTrustedGitBinary locates a regular executable git binary strictly
// inside TrustedSystemPATH without consulting ambient PATH.
func ResolveTrustedGitBinary() (string, error) {
	for dir := range strings.SplitSeq(TrustedSystemPATH, string(os.PathListSeparator)) {
		candidate := filepath.Join(dir, "git")
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 && unix.Faccessat(unix.AT_FDCWD, candidate, unix.X_OK, unix.AT_EACCESS) == nil {
			return candidate, nil
		}
	}
	return "", errors.New("trusted git binary unavailable")
}
