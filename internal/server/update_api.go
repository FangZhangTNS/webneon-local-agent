package server

import (
	"net/http"
	"os"
	"strings"

	"webllm-local-agent/internal/update"
)

// handleUpdateCheck implements GET /api/update/check.
// Manifest URL precedence: ?url= query override -> WLA_UPDATE_MANIFEST_URL ->
// persisted UIPrefs.UpdateManifestURL.
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}

	manifestURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if manifestURL == "" {
		manifestURL = strings.TrimSpace(os.Getenv("WLA_UPDATE_MANIFEST_URL"))
	}
	if manifestURL == "" && s.prefs != nil {
		manifestURL = strings.TrimSpace(s.prefs.Get().UpdateManifestURL)
	}

	connectedExtVer := ""
	if br := s.resolveAccountExtBridge(); br != nil {
		st := br.Status()
		if st.Connected {
			connectedExtVer = strings.TrimSpace(st.Version)
		}
	}

	expectedExtVer := readExpectedExtensionVersion(resolveExtensionDirFunc())

	res := update.Check(r.Context(), update.CheckOptions{
		ManifestURL:         manifestURL,
		CurrentVersion:      s.buildVersion,
		CurrentCommit:       s.buildCommit,
		ExpectedExtVersion:  expectedExtVer,
		ConnectedExtVersion: connectedExtVer,
	})
	writeOK(w, res)
}
