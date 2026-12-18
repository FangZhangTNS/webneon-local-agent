package version

import "strings"

const (
	Name                     = "WebNeon"
	Version                  = "0.1.0"
	ExpectedExtensionVersion = Version
)

var (
	Commit         = "dev"
	SourceBuild    = ""
	ExtensionBuild = ""
)

func NormalizedVersion() string {
	return Version
}

func Release() string {
	return "V" + strings.TrimSuffix(Version, ".0")
}

// NormalizedCommit returns the trimmed commit hash or "dev".
func NormalizedCommit() string {
	if c := strings.TrimSpace(Commit); c != "" {
		return c
	}
	return "dev"
}
