package protocol

type BridgeReadiness struct {
	Running       bool     `json:"running"`
	Ready         bool     `json:"ready"`
	Preset        string   `json:"preset"`
	Tools         []string `json:"tools"`
	Code          string   `json:"code,omitempty"`
	Hint          string   `json:"hint,omitempty"`
	Provider      string   `json:"provider,omitempty"`
	AccountID     string   `json:"accountId,omitempty"`
	ProfileID     string   `json:"profileId,omitempty"`
	LastCheckedAt string   `json:"lastCheckedAt,omitempty"`
	ExtensionDir  string   `json:"extensionDir,omitempty"`
}
