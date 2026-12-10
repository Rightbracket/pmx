package commands

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/audit"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/mail"
	"github.com/Rightbracket/pmx/internal/output"
)

type attachmentList struct {
	Ref         string          `json:"ref"`
	Attachments []attachmentRow `json:"attachments"`
	Untrusted   []string        `json:"untrusted_fields"`
}

func (l attachmentList) RenderText(w io.Writer) {
	if len(l.Attachments) == 0 {
		fmt.Fprintf(w, "%s has no attachments.\n", l.Ref)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "INDEX\tNAME\tTYPE\tSIZE\tINLINE")
	for _, at := range l.Attachments {
		inline := "-"
		if at.Inline {
			inline = "yes"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", at.Index, dash(at.Name), at.Type, humanSize(at.Size), inline)
	}
	tw.Flush()
}

type attachmentSaved struct {
	Ref    string `json:"ref"`
	Index  int    `json:"index"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Path   string `json:"path"`
	// The file is data from a stranger. pmx never opens or runs it.
	Untrusted []string `json:"untrusted_fields"`
}

func (r attachmentSaved) RenderText(w io.Writer) {
	fmt.Fprintf(w, "Saved attachment %d of %s (%s, %s) to\n  %s\n  SHA-256: %s\n", r.Index, r.Ref, r.Type, humanSize(r.Size), r.Path, r.SHA256)
	fmt.Fprintln(w, "The file comes from the sender of the message. pmx has not opened it.")
}

func (a *app) cmdAttachment() *cobra.Command {
	ls := &cobra.Command{
		Use:   "ls <ref>",
		Short: "List a message's attachments: name, type and size",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			ref, err := a.parseRef(s, args[0], config.CapAttachmentList)
			if err != nil {
				return err
			}
			m, err := a.openMailbox(s, ref.Account)
			if err != nil {
				return err
			}
			defer m.close()
			loc, err := m.resolve(ref)
			if err != nil {
				return err
			}
			return a.emit(attachmentList{Ref: loc.ref, Attachments: attachmentRows(loc.msg), Untrusted: []string{"name", "type"}})
		},
	}

	var out string
	get := &cobra.Command{
		Use:   "get <ref> <index>",
		Short: "Save one attachment into the profile's attachments directory",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			index, err := strconv.Atoi(args[1])
			if err != nil || index < 0 {
				return usagef("the attachment index must be a number from `pmx attachment ls`, not %q", args[1])
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			ref, err := a.parseRef(s, args[0], config.CapAttachmentSave)
			if err != nil {
				return err
			}
			p := s.res.Profile
			if p.AttachmentsDir == "" {
				return output.Errorf(output.ExitPermission, output.CodePermissionDenied,
					"profile %q has no attachments_dir, so it has nowhere to save attachments", p.Name).
					WithHint("ask the user to set attachments_dir (`pmx profile edit %s`)", p.Name)
			}
			m, err := a.openMailbox(s, ref.Account)
			if err != nil {
				return err
			}
			defer m.close()
			loc, err := m.resolve(ref)
			if err != nil {
				return err
			}
			parts := mail.Attachments(loc.msg.Parts)
			if index >= len(parts) {
				return output.Errorf(output.ExitNotFound, output.CodeNotFound, "%s has no attachment %d (it has %d)", loc.ref, index, len(parts)).
					WithHint("`pmx attachment ls %s` lists them", loc.ref)
			}
			part := parts[index]
			name := mail.SafeFilename(part.Filename, fmt.Sprintf("attachment-%d", index))
			target, err := attachmentTarget(a.env.Home, p.AttachmentsDir, out, name)
			if err != nil {
				return err
			}
			size, sum, err := a.saveAttachment(m, loc, part, target)
			result := "ok"
			if err != nil {
				result = "failed"
			}
			a.auditWarn(audit.Entry{
				Event: audit.EventAttachmentSave, Profile: p.Name, ProfileSource: s.res.ProfileSource, CodeSource: s.res.CodeSource,
				Command: a.command, Refs: []string{loc.ref}, Result: result, Detail: target,
			})
			if err != nil {
				return err
			}
			return a.emit(attachmentSaved{
				Ref: loc.ref, Index: index, Name: mail.OneLine(part.Filename), Type: mail.OneLine(part.Type),
				Size: size, SHA256: sum, Path: target, Untrusted: []string{"name", "type", "the saved file"},
			})
		},
	}
	get.Flags().StringVar(&out, "out", "", "file or directory to save to, inside the profile's attachments_dir (default: the attachment's own name there)")
	return group("attachment", "Attachments of a message", ls, get)
}

// attachmentTarget decides where an attachment may be written. The file must
// end up directly inside the profile's attachments_dir or one of its existing
// subdirectories, with symbolic links resolved, so no --out value and no link
// planted in that directory can make pmx write anywhere else (DESIGN.md §8).
func attachmentTarget(home, dir, out, name string) (string, error) {
	refuse := func(format string, args ...any) (string, error) {
		return "", output.Errorf(output.ExitPermission, output.CodePermissionDenied, format, args...)
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
	}
	if !filepath.IsAbs(dir) {
		return refuse("attachments_dir %q is not an absolute path", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", internal(fmt.Errorf("cannot create attachments_dir: %w", err))
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", internal(err)
	}

	target := filepath.Join(root, name)
	if out != "" {
		target = out
		if !filepath.IsAbs(target) {
			// A relative --out is relative to the attachments directory, not
			// to wherever the agent happens to be.
			target = filepath.Join(root, target)
		}
		target = filepath.Clean(target)
		if info, err := os.Stat(target); (err == nil && info.IsDir()) || strings.HasSuffix(out, "/") {
			target = filepath.Join(target, name)
		}
	}
	base := filepath.Base(target)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return "", usagef("--out %q does not name a file", out)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return refuse("the directory %s does not exist; attachments are saved in %s or an existing folder inside it", filepath.Dir(target), root)
		}
		return "", internal(err)
	}
	if parent != root && !strings.HasPrefix(parent, root+string(filepath.Separator)) {
		return refuse("attachments can only be saved inside %s", root)
	}
	return filepath.Join(parent, base), nil
}

// saveAttachment streams one part to a new file. It never overwrites, never
// follows a link at the target, and removes the file if the download fails.
func (a *app) saveAttachment(m *mailbox, loc *located, part mail.Part, target string) (int64, string, error) {
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return 0, "", usagef("%s already exists; pmx does not overwrite files", target).WithHint("pass --out with another name")
		}
		return 0, "", internal(err)
	}
	fail := func(err error) (int64, string, error) {
		f.Close()
		os.Remove(target)
		return 0, "", err
	}

	// Bridge sends the part transfer-encoded. Decode while it streams, so a
	// large attachment is never held in memory.
	pr, pw := io.Pipe()
	hash := sha256.New()
	type copied struct {
		n   int64
		err error
	}
	done := make(chan copied, 1)
	go func() {
		n, err := io.Copy(io.MultiWriter(f, hash), mail.TransferDecoder(pr, part.Encoding))
		pr.CloseWithError(err) // unblocks the writer if decoding failed
		done <- copied{n, err}
	}()
	found, ferr := m.sess.Part(loc.msg.UID, part.Path, pw, 0)
	pw.CloseWithError(ferr)
	res := <-done
	switch {
	case res.err != nil:
		// The decoder gave up; the fetch error, if any, is only its echo.
		return fail(internal(fmt.Errorf("the attachment could not be decoded: %w", res.err)))
	case ferr != nil:
		return fail(bridgeError(ferr))
	case !found:
		return fail(staleRef(loc.ref))
	}
	if err := f.Close(); err != nil {
		os.Remove(target)
		return 0, "", internal(err)
	}
	return res.n, hex.EncodeToString(hash.Sum(nil)), nil
}
