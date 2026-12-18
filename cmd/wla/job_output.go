package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/shellbridge"
)

func jobSelector(request string, ids []string) (url.Values, error) {
	request = strings.TrimSpace(request)
	switch {
	case request != "" && len(ids) == 0 && len(request) <= 256 && !strings.ContainsAny(request, "\r\n\x00"):
		return url.Values{"requestId": {request}}, nil
	case request == "" && len(ids) == 1 && strings.TrimSpace(ids[0]) != "":
		return url.Values{"id": {strings.TrimSpace(ids[0])}}, nil
	}
	return nil, errors.New("supply exactly one job ID or --request-id ID")
}

func readJob(cli *ipc.Client, q url.Values) (cliBridgeJob, error) {
	var job cliBridgeJob
	if err := cli.DoJSON(http.MethodGet, "/api/bridge/jobs/status?"+q.Encode(), nil, &job); err != nil {
		var api *ipc.HTTPError
		if errors.As(err, &api) && api.Code == "JOB_STATE_UNKNOWN" && json.Unmarshal(api.Data, &job) == nil && job.Status == "unknown" &&
			(!q.Has("id") || job.ID == q.Get("id")) && (!q.Has("requestId") || job.RequestID == q.Get("requestId")) {
			return job, contractFailure(err, job)
		}
		return cliBridgeJob{}, err
	}
	if job.ID == "" || job.Status == "" || (q.Has("id") && job.ID != q.Get("id")) || (q.Has("requestId") && job.RequestID != q.Get("requestId")) {
		return cliBridgeJob{}, errors.New("JOB_STATE_UNKNOWN: status response does not match the requested identity")
	}
	return job, nil
}

type jobEvent struct {
	JobID string          `json:"jobId"`
	Seq   int             `json:"seq"`
	Type  string          `json:"type"`
	Time  string          `json:"time"`
	Data  json.RawMessage `json:"data"`
}

func streamJobEvents(cli *ipc.Client, id string, since int, follow bool, poll time.Duration, out io.Writer) error {
	enc := json.NewEncoder(out)
	for {
		var page struct {
			ID, Status           string
			NextSeq, EarliestSeq int
			HasMore              bool
			Events               []jobEvent
		}
		q := url.Values{"id": {id}, "since": {strconv.Itoa(since)}}
		if err := cli.DoJSON(http.MethodGet, "/api/bridge/jobs/events?"+q.Encode(), nil, &page); err != nil {
			var api *ipc.HTTPError
			if errors.As(err, &api) && api.Code == "EVENT_GAP" {
				_ = json.Unmarshal(api.Data, &page)
				return contractFailure(err, map[string]any{"jobId": id, "since": since, "earliestSeq": page.EarliestSeq})
			}
			return err
		}
		if page.ID != id || page.Status == "" {
			return errors.New("JOB_STATE_UNKNOWN: event page identity mismatch")
		}
		gap := func() error {
			return contractFailure(errors.New("EVENT_GAP: expected a contiguous event sequence"), map[string]any{"jobId": id, "since": since, "earliestSeq": page.EarliestSeq})
		}
		for _, e := range page.Events {
			if e.JobID != id || e.Seq != since+1 || e.Type == "" || e.Time == "" || e.Data == nil {
				return gap()
			}
			if err := enc.Encode(e); err != nil {
				return cliAlreadyReportedError{err}
			}
			since = e.Seq
		}
		if since != page.NextSeq || (page.HasMore && len(page.Events) == 0) {
			return gap()
		}
		if page.HasMore {
			continue
		}
		if !follow || page.Status != "running" {
			return nil
		}
		time.Sleep(poll)
	}
}

type artifactInfo struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

func readWorkspaceArtifact(root, path string, entry artifactInfo) (string, error) {
	if root == "" || !filepath.IsLocal(path) || entry.Bytes < 0 || entry.Bytes > shellbridge.MaxSandboxDownload {
		return "", errors.New("invalid artifact reference")
	}
	f, err := os.OpenInRoot(root, path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != int64(entry.Bytes) {
		return "", errors.New("artifact size or type changed")
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(entry.Bytes)+1))
	if err != nil || len(raw) != entry.Bytes || runDigest(raw) != entry.SHA256 {
		return "", errors.New("artifact digest mismatch")
	}
	return string(raw), nil
}

func cmdJobArtifacts(opts globalOpts, args []string) error {
	fs := newFlagSet("jobs artifacts")
	request := fs.String("request-id", "", "look up a request instead of a job ID")
	export := fs.String("export", "", "name from the list of recorded outputs")
	dest := fs.String("out", "", "new local file for --export")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if (*export == "") != (*dest == "") {
		return errors.New("--export and --out must be used together")
	}
	q, err := jobSelector(*request, fs.Args())
	if err != nil {
		return err
	}
	q.Set("full", "1")
	cli, err := opts.client()
	if err != nil {
		return err
	}
	job, err := readJob(cli, q)
	if err != nil {
		return err
	}
	entries := make([]artifactInfo, 0)
	var selected string
	found := false
	add := func(name, source, body string) {
		if body == "" {
			return
		}
		entries = append(entries, artifactInfo{name, source, len(body), fmt.Sprintf("%x", sha256.Sum256([]byte(body)))})
		if name == *export {
			selected = body
			found = true
		}
	}
	if job.Result != nil {
		add("report.md", "result.report", job.Result.Report)
		add("summary.txt", "result.summary", job.Result.Summary)
		add("reply.txt", "result.lastReply", job.Result.LastReply)
	}
	for i, st := range job.Steps {
		if !st.OutputTruncated && st.Status != "not_started" {
			idx := max(0, job.StepCount-len(job.Steps)) + i
			add(fmt.Sprintf("step-%d.txt", idx), "tool.output", st.Output)
			if st.OK && st.Op == "save_from_sandbox" {
				var ref struct {
					DestPath, SHA256 string
					Bytes            int
				}
				if json.Unmarshal([]byte(st.Output), &ref) != nil || len(ref.SHA256) != 64 {
					continue
				}
				// Older SSH receipts recorded absolute filenames. Apply the same
				// workspace and digest checks before accepting a legacy reference.
				if filepath.IsAbs(ref.DestPath) && filepath.IsAbs(job.Root) {
					rel, relErr := filepath.Rel(job.Root, ref.DestPath)
					if relErr != nil || !filepath.IsLocal(rel) {
						continue
					}
					ws, wsErr := shellbridge.NewWorkspace(job.Root)
					if wsErr != nil {
						continue
					}
					_, local, resolveErr := ws.Resolve(rel, true)
					if resolveErr != nil {
						continue
					}
					ref.DestPath = local
				}
				if !filepath.IsLocal(ref.DestPath) {
					continue
				}
				entry := artifactInfo{fmt.Sprintf("web-%d.bin", idx), "workspace.save_from_sandbox", ref.Bytes, ref.SHA256}
				entries = append(entries, entry)
				if *export == entry.Name {
					selected, err = readWorkspaceArtifact(job.Root, ref.DestPath, entry)
					if err != nil {
						return fmt.Errorf("ARTIFACT_CHANGED: %w", err)
					}
					found = true
				}
			}
		}
	}
	if *dest != "" {
		if !found {
			return errors.New("ARTIFACT_NOT_FOUND: no matching retained artifact")
		}
		f, err := os.OpenFile(*dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return fmt.Errorf("EXPORT_FAILED: %w", err)
		}
		_, writeErr := io.WriteString(f, selected)
		if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
			return fmt.Errorf("EXPORT_FAILED: %w", err)
		}
	}
	printResult(opts, map[string]any{"jobId": job.ID, "status": job.Status, "artifacts": entries, "exported": *export, "path": *dest, "expiresAt": job.ExpiresAt, "resultOmitted": job.ResultOmitted}, func() {
		if *dest != "" {
			fmt.Println(*dest)
			return
		}
		for _, a := range entries {
			fmt.Printf("%s\t%d\t%s\n", a.Name, a.Bytes, a.SHA256)
		}
	})
	return nil
}
