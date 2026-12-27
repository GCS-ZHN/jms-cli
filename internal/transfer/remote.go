package transfer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/pkg/sftp"
)

// ResolveRemoteDst applies cp-like semantics to a remote destination path: if
// dstPath is an existing directory, the file is placed inside it as
// "<dstPath>/<srcBasename>"; otherwise dstPath is used verbatim (overwriting
// an existing file). Stat errors are treated as "does not exist", matching
// Python's resolve_remote_dst.
func ResolveRemoteDst(client *sftp.Client, dstPath, srcBasename string) string {
	if info, err := client.Stat(dstPath); err == nil && info.IsDir() {
		return strings.TrimRight(dstPath, "/") + "/" + srcBasename
	}
	return dstPath
}

// ResolveLocalDst applies cp-like semantics to a local destination path: if
// dstPath is an existing directory, the file is placed inside it as
// "<dstPath>/<srcBasename>"; otherwise dstPath is returned verbatim.
func ResolveLocalDst(dstPath, srcBasename string) string {
	lookup := dstPath
	if lookup == "" {
		lookup = "."
	}
	if info, err := os.Stat(lookup); err == nil && info.IsDir() {
		return filepath.Join(lookup, srcBasename)
	}
	return dstPath
}

// ListRemoteFiles lists a remote file or directory over SFTP.
//
// A file yields one FileInfo with Size from Stat; a directory yields its
// non-directory entries (hidden names starting with "." are skipped when
// skipHidden is true) and, when recursive, descends into subdirectories
// (skipping hidden directories when skipHidden is true). A missing or
// unstattable path returns a *NotFoundError classified as ErrNotFound and
// ErrSFTP. Directory entries keep server order, like Python's listdir_attr.
func ListRemoteFiles(ctx context.Context, client *sftp.Client, remotePath string, recursive, skipHidden bool) ([]FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: listing remote path %s", err, remotePath)
	}
	if client == nil {
		return nil, fmt.Errorf("%w: nil SFTP client", ErrSFTP)
	}
	info, err := client.Stat(remotePath)
	if err != nil {
		return nil, &NotFoundError{Path: remotePath, Remote: true, Err: err}
	}
	if !info.IsDir() {
		return []FileInfo{{SrcPath: remotePath, Size: info.Size()}}, nil
	}
	return listRemoteDir(ctx, client, remotePath, recursive, skipHidden)
}

func listRemoteDir(ctx context.Context, client *sftp.Client, dir string, recursive, skipHidden bool) ([]FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: listing remote path %s", err, dir)
	}
	entries, err := client.ReadDir(dir)
	if err != nil {
		return nil, wrapSFTPError("list", dir, err)
	}
	files := make([]FileInfo, 0)
	prefix := strings.TrimRight(dir, "/")
	for _, entry := range entries {
		name := entry.Name()
		if skipHidden && strings.HasPrefix(name, ".") {
			continue
		}
		fullPath := prefix + "/" + name
		if entry.IsDir() {
			if !recursive {
				continue
			}
			children, err := listRemoteDir(ctx, client, fullPath, true, skipHidden)
			if err != nil {
				return nil, err
			}
			files = append(files, children...)
			continue
		}
		files = append(files, FileInfo{SrcPath: fullPath, Size: entry.Size()})
	}
	return files, nil
}

// ListLocalFiles lists a local file or directory.
//
// The returned src paths are cleaned like Python's pathlib paths. A single
// regular file yields one entry. A directory yields its regular files
// (following symlinks to files as Python's Path.is_file does); with recursive
// it walks all subdirectories. When skipHidden is true, entries whose name
// (or, for recursive walks, any path component below the root) starts with
// "." are skipped; the root itself is never treated as hidden. A missing
// path returns *NotFoundError (ErrNotFound and ErrLocalIO). Ordering is
// deterministic (lexical); Python's order is filesystem-defined.
func ListLocalFiles(localPath string, recursive, skipHidden bool) ([]FileInfo, error) {
	root := filepath.Clean(localPath)
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &NotFoundError{Path: localPath, Remote: false, Err: err}
		}
		return nil, wrapLocalError("stat", root, err)
	}
	if info.Mode().IsRegular() {
		return []FileInfo{{SrcPath: root, Size: info.Size()}}, nil
	}
	if !info.IsDir() {
		return nil, wrapLocalError("list", root, errors.New("not a regular file or directory"))
	}

	files := make([]FileInfo, 0)
	if recursive {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return wrapLocalError("walk", p, walkErr)
			}
			if p == root {
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return wrapLocalError("walk", p, err)
			}
			if skipHidden && hasHiddenComponent(rel) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			st, err := os.Stat(p) // follows symlinks, like Path.is_file()
			if err != nil {
				// Broken or unreadable links are skipped, matching Path.is_file.
				return nil
			}
			if !st.Mode().IsRegular() {
				return nil
			}
			files = append(files, FileInfo{SrcPath: p, Size: st.Size()})
			return nil
		})
		if err != nil {
			return nil, err
		}
		return files, nil
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, wrapLocalError("list", root, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if skipHidden && strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(root, name)
		st, err := os.Stat(full) // follows symlinks; skips broken links
		if err != nil {
			continue
		}
		if st.Mode().IsRegular() {
			files = append(files, FileInfo{SrcPath: full, Size: st.Size()})
		}
	}
	return files, nil
}

func hasHiddenComponent(rel string) bool {
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

// relativeRemote mirrors Python's service._relative: strip the "base/"
// prefix from a remote path, falling back to the basename.
func relativeRemote(base, remotePath string) string {
	if strings.HasPrefix(remotePath, base+"/") {
		return remotePath[len(base)+1:]
	}
	return path.Base(remotePath)
}
