// Package backup is the data-safety subsystem: scheduled archives of the
// database dump and the storage files per mode (full, database,
// documents), retention, restore with path rewriting, the rsync mirror to
// a remote or local target, the due-scheduling that reads run history, and
// the backup and mirror task handlers.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/version"
)

// BackupMode is what an archive covers: the whole installation, the
// database only, or the documents only.
type BackupMode string

// The archive modes.
const (
	BackupModeFull      BackupMode = "full"
	BackupModeDatabase  BackupMode = "database"
	BackupModeDocuments BackupMode = "documents"
)

// Valid reports whether the mode is one of the declared archive modes.
func (m BackupMode) Valid() bool {
	_, ok := config.ValidBackupModes[string(m)]
	return ok
}

// Manifest is the archive's self-description, written at its root: the
// format, the covered mode, the sizes and hashes, and the original
// storage directory so restore can rewrite paths.
type Manifest struct {
	Version           int        `json:"version"`
	Format            string     `json:"format"`
	Mode              BackupMode `json:"mode,omitempty"`
	Timestamp         string     `json:"timestamp"`
	AppVersion        string     `json:"app_version"`
	DbSizeBytes       int64      `json:"db_size_bytes"`
	StorageFilesCount int64      `json:"storage_files_count"`
	StorageSizeBytes  int64      `json:"storage_size_bytes"`
	ConfigHash        string     `json:"config_hash"`
	StorageDir        string     `json:"storage_dir,omitempty"`
}

// BackupResult reports one archive run: path, size, counts, and the
// manifest stored inside it.
type BackupResult struct {
	Path        string    `json:"path"`
	SizeBytes   int64     `json:"size_bytes"`
	FilesCount  int64     `json:"files_count"`
	DbSizeBytes int64     `json:"db_size_bytes"`
	Manifest    *Manifest `json:"manifest"`
}

// Create builds one archive in backupDir: an SQL dump of the schema and data (documents-only mode skips),
// the storage files per mode, and the sanitized manifest are staged in a temporary directory inside
// backupDir and streamed into the archive; it refuses to start when backupDir lacks estimated space.
func Create(ctx context.Context, db *sql.DB, schemaFS embed.FS, mode BackupMode, backupDir, configPath, storageDir string) (*BackupResult, error) {
	if mode == "" {
		mode = BackupModeFull
	}
	if !mode.Valid() {
		return nil, fmt.Errorf("invalid backup mode %q", mode)
	}
	if mode != BackupModeDocuments && db == nil {
		return nil, fmt.Errorf("database connection is nil")
	}
	if err := checkBackupDiskSpace(backupDir, mode); err != nil {
		return nil, fmt.Errorf("check disk space: %w", err)
	}
	tmpDir, err := os.MkdirTemp(backupDir, "edub-backup-staging-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	var dbSizeBytes int64
	if mode != BackupModeDocuments {
		sqlPath := filepath.Join(tmpDir, "edub.sql")
		if err := writeSQLDump(ctx, db, schemaFS, sqlPath); err != nil {
			return nil, err
		}

		dbInfo, err := os.Stat(sqlPath)
		if err != nil {
			return nil, fmt.Errorf("stat sql dump: %w", err)
		}
		dbSizeBytes = dbInfo.Size()
	}

	configHash, err := fileHash(configPath)
	if err != nil {
		return nil, fmt.Errorf("hash config: %w", err)
	}

	storageFilesCount := int64(0)
	storageSizeBytes := int64(0)
	if mode != BackupModeDatabase {
		// Best-effort sizing: the walk function never reports an error.
		_ = filepath.Walk(storageDir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if !info.IsDir() {
				storageFilesCount++
				storageSizeBytes += info.Size()
			}
			return nil
		})
	}

	configCopyPath := filepath.Join(tmpDir, "config.yaml")
	if err := copyFile(configPath, configCopyPath); err != nil {
		return nil, fmt.Errorf("copy config: %w", err)
	}

	manifest := &Manifest{
		Version:           1,
		Format:            "sql-dump",
		Mode:              mode,
		Timestamp:         time.Now().UTC().Format(time.RFC3339),
		AppVersion:        version.Version,
		DbSizeBytes:       dbSizeBytes,
		StorageFilesCount: storageFilesCount,
		StorageSizeBytes:  storageSizeBytes,
		ConfigHash:        fmt.Sprintf("sha256:%x", configHash),
		StorageDir:        storageDir,
	}

	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "manifest.json"), manifestData, 0644); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}

	backupName := fmt.Sprintf("edub-backup-%s-%s.tar.gz", mode, time.Now().UTC().Format("2006-01-02T15-04-05"))
	backupPath := filepath.Join(backupDir, backupName)

	if err := createTarGz(backupPath, tmpDir, storageDir, mode); err != nil {
		_ = os.Remove(backupPath)
		return nil, fmt.Errorf("create tar.gz: %w", err)
	}

	archiveInfo, err := os.Stat(backupPath)
	if err != nil {
		return nil, fmt.Errorf("stat archive: %w", err)
	}

	return &BackupResult{
		Path:        backupPath,
		SizeBytes:   archiveInfo.Size(),
		FilesCount:  storageFilesCount,
		DbSizeBytes: dbSizeBytes,
		Manifest:    manifest,
	}, nil
}

func writeSQLDump(ctx context.Context, db *sql.DB, schemaFS embed.FS, sqlPath string) error {
	f, err := os.Create(sqlPath)
	if err != nil {
		return fmt.Errorf("create sql file: %w", err)
	}
	defer f.Close()

	if err := database.DumpSchemaAndData(ctx, db, schemaFS, f); err != nil {
		return fmt.Errorf("dump schema and data: %w", err)
	}
	return nil
}

const (
	gib                int64 = 1024 * 1024 * 1024
	backupSpaceMargin        = 1.05
	defaultBackupSpace int64 = 2 * gib
)

// checkBackupDiskSpace fails when backupDir cannot hold the next backup of mode: the requirement is
// estimated from the newest archive of the same mode, or the fixed floor when no archive is usable.
func checkBackupDiskSpace(backupDir string, mode BackupMode) error {
	required, err := requiredBackupBytes(backupDir, mode)
	if err != nil {
		return err
	}

	var st syscall.Statfs_t
	if err := syscall.Statfs(backupDir, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", backupDir, err)
	}
	free := st.Bavail * uint64(st.Bsize)
	if free < uint64(required) {
		return fmt.Errorf("insufficient disk space on %s: backup needs ~%.1f GB, %.1f GB available — "+
			"free space in the output directory", backupDir, float64(required)/float64(gib),
			float64(free)/float64(gib))
	}
	return nil
}

// requiredBackupBytes estimates the space the next backup of mode needs in backupDir: the dump size
// recorded by the newest same-mode archive plus that archive's file size, scaled by the restore margin.
// An archive that cannot be read falls back to the floor instead of failing the backup it sizes.
func requiredBackupBytes(backupDir string, mode BackupMode) (int64, error) {
	archives, err := backupArchives(backupDir, mode)
	if err != nil {
		return 0, err
	}
	if len(archives) == 0 {
		return defaultBackupSpace, nil
	}

	previous := archives[len(archives)-1]
	manifest, err := ValidateArchive(previous)
	if err != nil {
		return defaultBackupSpace, nil
	}
	info, err := os.Stat(previous)
	if err != nil {
		return defaultBackupSpace, nil
	}
	required := manifest.DbSizeBytes + info.Size()
	if required <= 0 {
		required = defaultBackupSpace
	}
	return int64(float64(required) * backupSpaceMargin), nil
}

// backupArchives lists the archive paths of one mode in backupDir, oldest first, selected by the name
// rules retention applies: regular files only, a .tar.gz suffix, the mode prefix, and the legacy untagged
// full-backup names.
func backupArchives(backupDir string, mode BackupMode) ([]string, error) {
	if mode == "" {
		mode = BackupModeFull
	}
	prefix := fmt.Sprintf("edub-backup-%s-", mode)
	legacyPrefix := ""
	if mode == BackupModeFull {
		legacyPrefix = "edub-backup-"
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return nil, fmt.Errorf("read backup dir: %w", err)
	}

	var backups []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if !strings.HasSuffix(e.Name(), ".tar.gz") {
			continue
		}
		if strings.HasPrefix(e.Name(), prefix) {
			backups = append(backups, filepath.Join(backupDir, e.Name()))
			continue
		}
		// older archives have no mode segment and were always full backups; the prefix must be followed by
		// a digit (a year) so the match does not sweep up the mode-tagged archives
		if legacyPrefix != "" && strings.HasPrefix(e.Name(), legacyPrefix) {
			rest := e.Name()[len(legacyPrefix):]
			if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
				backups = append(backups, filepath.Join(backupDir, e.Name()))
			}
		}
	}
	slices.Sort(backups)
	return backups, nil
}

// ApplyRetention prunes the backup directory for one mode down to keep archives, oldest first; zero
// keep is a no-op.
func ApplyRetention(backupDir string, mode BackupMode, keep int) error {
	if keep <= 0 {
		return nil
	}

	backups, err := backupArchives(backupDir, mode)
	if err != nil {
		return err
	}
	if len(backups) <= keep {
		return nil
	}

	toRemove := backups[:len(backups)-keep]
	for _, p := range toRemove {
		if err := os.Remove(p); err != nil {
			return fmt.Errorf("remove old backup %s: %w", p, err)
		}
	}

	return nil
}

func createTarGz(dstPath, tmpDir, storageDir string, mode BackupMode) (err error) {
	f, err := os.OpenFile(dstPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("create archive: %w", err)
	}
	// A close error is the only report a failed flush gets, so each close
	// is checked; a failure only surfaces when no earlier error already
	// explains the run
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close archive file: %w", cerr)
		}
	}()

	gw, err := gzip.NewWriterLevel(f, gzip.BestSpeed)
	if err != nil {
		return fmt.Errorf("create gzip writer: %w", err)
	}
	defer func() {
		if cerr := gw.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close gzip writer: %w", cerr)
		}
	}()

	tw := tar.NewWriter(gw)
	defer func() {
		if cerr := tw.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close tar writer: %w", cerr)
		}
	}()

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return fmt.Errorf("read tmp dir: %w", err)
	}

	// the manifest is placed first so archive validation reads it without decompressing the dump contents
	for i, entry := range entries {
		if entry.Name() == "manifest.json" {
			entries[0], entries[i] = entries[i], entries[0]
			break
		}
	}

	for _, entry := range entries {
		path := filepath.Join(tmpDir, entry.Name())
		if err := addToTar(tw, path, entry.Name()); err != nil {
			return fmt.Errorf("add %s to tar: %w", entry.Name(), err)
		}
	}

	if mode != BackupModeDatabase {
		if _, err := os.Stat(storageDir); err == nil {
			if err := addToTar(tw, storageDir, "storage"); err != nil {
				return fmt.Errorf("add storage to tar: %w", err)
			}
		}
	}

	return nil
}

func addToTar(tw *tar.Writer, srcPath, arcPath string) error {
	info, err := os.Stat(srcPath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return filepath.Walk(srcPath, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(srcPath, path)
			if err != nil {
				return err
			}
			relPath := filepath.Join(arcPath, rel)
			header, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			header.Name = relPath
			if info.IsDir() {
				header.Name += "/"
			}
			if err := tw.WriteHeader(header); err != nil {
				return err
			}
			if !info.IsDir() {
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()
				if _, err := io.Copy(tw, f); err != nil {
					return err
				}
			}
			return nil
		})
	}

	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = arcPath
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(tw, f)
	return err
}

func copyFile(src, dst string) error {
	s, err := os.Open(src)
	if err != nil {
		return err
	}
	defer s.Close()

	d, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer d.Close()

	if _, err := io.Copy(d, s); err != nil {
		return err
	}

	if info, err := os.Stat(src); err == nil {
		_ = os.Chmod(dst, info.Mode())
	}

	return nil
}

func fileHash(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}
