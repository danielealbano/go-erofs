package erofstest

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

var errMkfsNotFound = errors.New("mkfs.erofs not found in $PATH")

// errMkfsVersionUnknown means mkfs.erofs is in $PATH but lacks -V/--version
// (older distro packages). CheckMkfsVersion treats it as "version unknown,
// not below minimum" so tests still run.
var errMkfsVersionUnknown = errors.New("mkfs.erofs version unknown (older binary without -V)")

// CheckMkfsVersion returns (less, err): less = current<minimum (true if version
// unknown). err is non-nil only if mkfs.erofs is missing or fails unexpectedly.
func CheckMkfsVersion(minimum string) (bool, error) {
	ver, err := mkfsVersion()
	if err != nil {
		if errors.Is(err, errMkfsVersionUnknown) {
			return true, nil
		}
		return false, err
	}
	cur, err := parseVersion(ver)
	if err != nil {
		return false, fmt.Errorf("parsing mkfs.erofs version %q: %w", ver, err)
	}
	min, err := parseVersion(minimum)
	if err != nil {
		return false, fmt.Errorf("parsing minimum version %q: %w", minimum, err)
	}
	return cur.less(min), nil
}

type semver struct {
	major, minor, patch int
}

func (v semver) less(other semver) bool {
	if v.major != other.major {
		return v.major < other.major
	}
	if v.minor != other.minor {
		return v.minor < other.minor
	}
	return v.patch < other.patch
}

func parseVersion(s string) (semver, error) {
	parts := strings.SplitN(s, ".", 3)
	var v semver
	var err error
	if len(parts) < 1 {
		return v, fmt.Errorf("empty version string")
	}
	v.major, err = strconv.Atoi(parts[0])
	if err != nil {
		return v, fmt.Errorf("invalid major version: %w", err)
	}
	if len(parts) >= 2 {
		v.minor, err = strconv.Atoi(parts[1])
		if err != nil {
			return v, fmt.Errorf("invalid minor version: %w", err)
		}
	}
	if len(parts) >= 3 {
		v.patch, err = strconv.Atoi(parts[2])
		if err != nil {
			return v, fmt.Errorf("invalid patch version: %w", err)
		}
	}
	return v, nil
}

func mkfsVersion() (string, error) {
	if _, err := exec.LookPath("mkfs.erofs"); err != nil {
		return "", fmt.Errorf("%w: %v", errMkfsNotFound, err)
	}
	for _, flag := range []string{"-V", "--version"} {
		out, err := exec.Command("mkfs.erofs", flag).CombinedOutput()
		if err != nil {
			continue
		}
		line := strings.SplitN(string(out), "\n", 2)[0]
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		return strings.TrimPrefix(fields[len(fields)-1], "v"), nil
	}
	return "", errMkfsVersionUnknown
}
