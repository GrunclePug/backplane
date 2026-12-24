package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

const maxConfigImportBytes = 10 << 20 // 10 MiB

func (s *Server) handleBackupsPage(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.ConfigCounts(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	backupDir := s.cfg.ResolvedBackupDir()
	snaps, snapErr := store.ListSnapshots(backupDir)
	meta := s.pageMeta(r, "Backups", "backups")
	if snapErr != nil && meta.FlashErr == "" {
		meta.FlashErr = snapErr.Error()
	}

	s.render(w, r, http.StatusOK, views.BackupsPage(meta, views.BackupsViewData{
		Counts:         counts,
		BackupDir:      backupDir,
		BackupInterval: s.cfg.BackupInterval,
		BackupKeep:     s.cfg.BackupKeep,
		Snapshots:      snaps,
	}))
}

func (s *Server) handleExportConfigJSON(w http.ResponseWriter, r *http.Request) {
	bundle, err := s.store.ExportConfig(r.Context(), s.version)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	raw, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		http.Error(w, "encode config export", http.StatusInternalServerError)
		return
	}
	raw = append(raw, '\n')

	filename := fmt.Sprintf("backplane-config-%s.json", time.Now().UTC().Format("20060102-150405"))
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "export_config", "backup", filename, fmt.Sprintf("%d racks, %d networks, %d dashboards", len(bundle.Racks), len(bundle.Networks), len(bundle.Dashboards)), "ok")

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	_, _ = w.Write(raw)
}

func (s *Server) handleImportConfigJSON(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxConfigImportBytes)
	if err := r.ParseMultipartForm(maxConfigImportBytes); err != nil {
		redirectWithMsg(w, r, "/backups", "err", "Could not read the file. It can have up to 10 MB.")
		return
	}
	mode := strings.TrimSpace(r.FormValue("mode"))
	if mode != store.ImportModeReplace {
		mode = store.ImportModeMerge
	}

	file, header, err := r.FormFile("config_file")
	if err != nil {
		redirectWithMsg(w, r, "/backups", "err", "Choose a setup file first")
		return
	}
	defer func() { _ = file.Close() }()

	raw, err := io.ReadAll(io.LimitReader(file, maxConfigImportBytes+1))
	if err != nil {
		redirectWithMsg(w, r, "/backups", "err", "Could not read the file")
		return
	}
	if len(raw) > maxConfigImportBytes {
		redirectWithMsg(w, r, "/backups", "err", "The file is larger than 10 MB")
		return
	}

	var bundle store.ConfigBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		redirectWithMsg(w, r, "/backups", "err", "This is not a setup file: "+err.Error())
		return
	}
	if err := store.ValidateConfigBundle(bundle); err != nil {
		redirectWithMsg(w, r, "/backups", "err", "Nothing changed, because the file has a mistake: "+err.Error())
		return
	}

	// Take an automatic SQLite safety snapshot before a destructive replace import.
	var safetySnap string
	if mode == store.ImportModeReplace {
		if backupDir := s.cfg.ResolvedBackupDir(); backupDir != "" {
			info, err := s.store.CreateSnapshot(r.Context(), backupDir, s.cfg.BackupKeep)
			if err != nil {
				redirectWithMsg(w, r, "/backups", "err", "Nothing changed, because the backup before it failed: "+err.Error())
				return
			}
			safetySnap = info.Name
		}
	}

	summary, err := s.store.ImportConfig(r.Context(), bundle, mode)
	if err != nil {
		s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "import_config", "backup", header.Filename, err.Error(), "error")
		redirectWithMsg(w, r, "/backups", "err", "Nothing changed: "+err.Error())
		return
	}

	s.ints.ReconcileAll(r.Context())
	s.broker.Publish("probes", "imported")
	s.broker.Publish("alerts", "imported")
	s.broker.Publish("fleet", "imported")

	detail := fmt.Sprintf("mode=%s racks=%d devices=%d cables=%d networks=%d ips=%d probes=%d dashboards=%d hosts=%d",
		summary.Mode, summary.Racks, summary.Devices, summary.Cables, summary.Networks, summary.Allocations, summary.Probes, summary.Dashboards, summary.ManagedHosts)
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "import_config", "backup", header.Filename, detail, "ok")

	msg := fmt.Sprintf("Brought in %d racks, %d devices, %d cables, %d networks, %d monitors, %d dashboards and %d machines.",
		summary.Racks, summary.Devices, summary.Cables, summary.Networks, summary.Probes, summary.Dashboards, summary.ManagedHosts)
	if summary.UnlinkedDevices > 0 {
		msg += fmt.Sprintf(" Without live data, because another device already has it: %d.", summary.UnlinkedDevices)
	}
	if summary.RedactedIntegrations > 0 {
		msg += fmt.Sprintf(" Integrations that are off until you enter their keys: %d.", summary.RedactedIntegrations)
	}
	if summary.RedactedProbes > 0 {
		msg += fmt.Sprintf(" Monitors that are off: %d. Complete their address and save it, then press Resume.", summary.RedactedProbes)
	}
	if safetySnap != "" {
		msg += " The backup from before is " + safetySnap + "."
	}
	redirectWithMsg(w, r, "/backups", "ok", msg)
}

// allowDatabaseDownload asks for a 2FA code when sensitive actions need one. The database
// holds API keys and the 2FA secret itself.
func (s *Server) allowDatabaseDownload(w http.ResponseWriter, r *http.Request) bool {
	sess := currentSession(r)
	return !sess.Effective2FAOnSensitive() || s.verify2FACode(w, r, sess, "/backups", "backup")
}

func (s *Server) handleDownloadSQLiteBackup(w http.ResponseWriter, r *http.Request) {
	if !s.allowDatabaseDownload(w, r) {
		return
	}
	tmpDir, err := os.MkdirTemp("", "backplane-hot-*")
	if err != nil {
		http.Error(w, "create private temp dir", http.StatusInternalServerError)
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		http.Error(w, "secure temp dir", http.StatusInternalServerError)
		return
	}
	tmpPath := filepath.Join(tmpDir, "backplane-hot.db")

	if err := s.store.VacuumInto(r.Context(), tmpPath); err != nil {
		http.Error(w, "create sqlite backup: "+err.Error(), http.StatusInternalServerError)
		return
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		http.Error(w, "open sqlite backup", http.StatusInternalServerError)
		return
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		http.Error(w, "stat sqlite backup", http.StatusInternalServerError)
		return
	}

	filename := fmt.Sprintf("backplane-%s.db", time.Now().UTC().Format("20060102-150405"))
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "download_sqlite_backup", "backup", filename, fmt.Sprintf("%d bytes", st.Size()), "ok")

	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	_, _ = io.Copy(w, f)
}

func (s *Server) handleCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	backupDir := s.cfg.ResolvedBackupDir()
	if backupDir == "" {
		redirectWithMsg(w, r, "/backups", "err", "Backups on this server need a folder. Set BACKPLANE_BACKUP_DIR.")
		return
	}
	info, err := s.store.CreateSnapshot(r.Context(), backupDir, s.cfg.BackupKeep)
	if err != nil {
		s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_snapshot", "backup", backupDir, err.Error(), "error")
		redirectWithMsg(w, r, "/backups", "err", "The backup failed: "+err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_snapshot", "backup", info.Name, fmt.Sprintf("%d bytes", info.SizeBytes), "ok")
	redirectWithMsg(w, r, "/backups", "ok", fmt.Sprintf("Backup made (%s)", views.FormatBytes(info.SizeBytes)))
}

func (s *Server) handleDownloadSnapshot(w http.ResponseWriter, r *http.Request) {
	backupDir := s.cfg.ResolvedBackupDir()
	name := r.PathValue("name")
	full, err := store.ResolveSnapshotPath(backupDir, name)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err == nil && !s.allowDatabaseDownload(w, r) {
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		http.Error(w, "stat snapshot", http.StatusInternalServerError)
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "download_snapshot", "backup", name, fmt.Sprintf("%d bytes", st.Size()), "ok")

	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	_, _ = io.Copy(w, f)
}

func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	backupDir := s.cfg.ResolvedBackupDir()
	name := r.PathValue("name")
	if err := store.DeleteSnapshot(backupDir, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			redirectWithMsg(w, r, "/backups", "err", "This backup is gone")
			return
		}
		redirectWithMsg(w, r, "/backups", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_snapshot", "backup", name, "deleted", "ok")
	redirectWithMsg(w, r, "/backups", "ok", "Backup deleted")
}
