package headscale

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	_ "modernc.org/sqlite"
)

// dbSuffixes are the database's files, the database first.
var dbSuffixes = []string{"", "-wal", "-shm", "-journal"}

// copyFile copies a regular file with its mode and owner. It never follows a link, neither at
// the source nor at the destination, which must not exist.
func copyFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = giveOwner(out, st)
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func giveOwner(f *os.File, like os.FileInfo) error {
	if uid, gid, ok := ownerOf(like); ok && os.Geteuid() == 0 {
		if err := f.Chown(uid, gid); err != nil {
			return err
		}
	}
	return f.Chmod(like.Mode().Perm())
}

// copyTree copies a mounted directory or file. Sockets and the like are left out; skip are
// source paths that are not copied.
func copyTree(src, dst string, skip []string) error {
	return filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch {
		case slices.Contains(skip, p):
			return nil
		case e.IsDir():
			st, err := e.Info()
			if err != nil {
				return err
			}
			if err := os.Mkdir(to, 0o700); err != nil {
				return err
			}
			d, err := os.Open(to)
			if err != nil {
				return err
			}
			defer d.Close()
			return giveOwner(d, st)
		case e.Type().IsRegular():
			return copyFile(p, to)
		case e.Type()&os.ModeSymlink != 0:
			return fmt.Errorf("%s is a symbolic link", p)
		}
		return nil
	})
}

// hotCopy writes a consistent copy of the running Headscale's database.
func hotCopy(ctx context.Context, src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: src}).EscapedPath()+"?mode=ro&_pragma=busy_timeout(15000)")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return fmt.Errorf("copy Headscale's database: %w", err)
	}
	copied, err := sql.Open("sqlite", "file:"+(&url.URL{Path: dst}).EscapedPath())
	if err != nil {
		return err
	}
	defer copied.Close()
	var verdict string
	if err := copied.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&verdict); err != nil {
		return fmt.Errorf("check the copy of Headscale's database: %w", err)
	}
	if verdict != "ok" {
		return errors.New("Headscale's database is damaged (integrity_check): " + tail(verdict, 200))
	}
	f, err := os.OpenFile(dst, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := giveOwner(f, st); err != nil {
		return err
	}
	return f.Sync()
}

// readNodes lists the nodes in a copy of the database (none before Headscale's first start).
func readNodes(ctx context.Context, db string) ([]listedNode, error) {
	c, err := sql.Open("sqlite", "file:"+(&url.URL{Path: db}).EscapedPath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var n int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'nodes'").Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	rows, err := c.QueryContext(ctx, "SELECT id, coalesce(ipv4, ''), coalesce(ipv6, '') FROM nodes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []listedNode
	for rows.Next() {
		var node listedNode
		ips := make([]string, 2)
		if err := rows.Scan(&node.ID, &ips[0], &ips[1]); err != nil {
			return nil, err
		}
		node.IPs = ips
		out = append(out, node)
	}
	return out, rows.Err()
}

// newBackup makes the directory of this operation's copies.
func (h *Helper) newBackup() (string, error) {
	if err := privateDir(h.Backups); err != nil {
		return "", err
	}
	base := filepath.Join(h.Backups, h.Now().UTC().Format("20060102-150405"))
	for i := range 100 {
		dir := base
		if i > 0 {
			dir += "-" + strconv.Itoa(i)
		}
		if err := os.Mkdir(dir, 0o700); err == nil {
			return dir, nil
		} else if !os.IsExist(err) {
			return "", err
		}
	}
	return "", errors.New("no free name for the backup")
}

// coldCopy copies the stopped Headscale's directories, with a list of where each belongs.
func coldCopy(dir string, roots []string) error {
	where := map[string]string{}
	for i, root := range roots {
		name := "mount-" + strconv.Itoa(i)
		if err := copyTree(root, filepath.Join(dir, name), nil); err != nil {
			return fmt.Errorf("back up %s: %w", root, err)
		}
		where[name] = root
	}
	b, err := json.MarshalIndent(where, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, "paths.json"), b, 0o600, -1, -1)
}

// inBackup is the copy of a host file in a backup ("": it was not copied).
func inBackup(dir, file string) string {
	b, err := readRegular(filepath.Join(dir, "paths.json"))
	var where map[string]string
	if err != nil || json.Unmarshal(b, &where) != nil {
		return ""
	}
	for name, root := range where {
		rel, err := filepath.Rel(root, file)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		return filepath.Join(dir, name, rel)
	}
	return ""
}

// replaceFile puts a durable copy of src in dst's place: dst is never missing or partial.
func replaceFile(src, dst string) error {
	tmp := dst + ".berth-new"
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := copyFile(src, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// restore puts the database and the keys of a backup back. The files it replaces are kept in
// the backup under "failed", for an investigation. Headscale must be stopped, and until this
// returns nil it must be repeated before Headscale starts (Journal.Restoring).
func (h *Helper) restore(dir, database string, keys []string) error {
	do := func(name string, f func() error) error {
		if h.fault != nil {
			if err := h.fault(name); err != nil {
				return err
			}
		}
		return f()
	}
	src := inBackup(dir, database)
	if src == "" {
		return errors.New("the backup holds no database")
	}
	if _, err := os.Lstat(src); err != nil {
		return fmt.Errorf("the backup holds no database: %w", err)
	}
	failed := filepath.Join(dir, "failed")
	if err := os.Mkdir(failed, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	// All of them before the first change: apart they are worth nothing.
	for _, suffix := range dbSuffixes {
		cur, kept := database+suffix, filepath.Join(failed, filepath.Base(database)+suffix)
		if _, err := os.Lstat(cur); os.IsNotExist(err) {
			continue
		}
		if _, err := os.Lstat(kept); err == nil {
			continue // a second attempt keeps the first copy
		}
		if err := do("keep "+suffix, func() error { return replaceFile(cur, kept) }); err != nil {
			return err
		}
	}
	// The journals go before the database changes: SQLite would replay them onto the restored one.
	for _, suffix := range dbSuffixes[1:] {
		if err := do("remove "+suffix, func() error { return os.Remove(database + suffix) }); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := syncDir(filepath.Dir(database)); err != nil {
		return err
	}
	for _, suffix := range dbSuffixes {
		if _, err := os.Lstat(src + suffix); err != nil {
			continue
		}
		if err := do("restore "+suffix, func() error { return replaceFile(src+suffix, database+suffix) }); err != nil {
			return err
		}
	}
	dirs := []string{filepath.Dir(database)}
	for _, key := range keys {
		from := inBackup(dir, key)
		want, err := readRegular(from)
		if from == "" || err != nil {
			continue
		}
		if have, err := readRegular(key); err == nil && string(have) == string(want) {
			continue
		}
		if err := do("key "+filepath.Base(key), func() error { return replaceFile(from, key) }); err != nil {
			return err
		}
		dirs = append(dirs, filepath.Dir(key))
	}
	for _, d := range dirs {
		if err := syncDir(d); err != nil {
			return err
		}
	}
	return nil
}

// pruneBackups keeps the newest copies. Names sort by time.
func (h *Helper) pruneBackups() {
	es, err := os.ReadDir(h.Backups)
	if err != nil {
		return
	}
	var dirs []string
	for _, e := range es {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	slices.Sort(dirs)
	for len(dirs) > keepBackups {
		if err := os.RemoveAll(filepath.Join(h.Backups, dirs[0])); err != nil {
			h.Log("remove old backup %s: %v", dirs[0], err)
		}
		dirs = dirs[1:]
	}
}
