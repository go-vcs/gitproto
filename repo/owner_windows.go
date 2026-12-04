//go:build windows

package repo

import (
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// hostPlatform reads the owner SID of an opened handle (GetSecurityInfo) and
// compares it with the SID of the process token's user. Git for Windows also
// accepts a path owned by the Administrators group when the process is an
// elevated member of it; self reports that SID in that case only.
func hostPlatform() platform {
	return platform{
		// GetSecurityInfo on the opened handle, so the verdict is about the
		// object the repository is read through and not about a name that
		// could be swapped after the check. Reading the owner needs the
		// READ_CONTROL access right on the handle: os.Root opens a file
		// read-only with FILE_GENERIC_READ, whose STANDARD_RIGHTS_READ
		// part is READ_CONTROL (winnt.h). INFERRED, never run on Windows;
		// if the handle lacked it, the call fails and the open is refused.
		owner: func(f *os.File, _ fs.FileInfo) (string, error) {
			sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
			if err != nil {
				return "", err
			}
			sid, _, err := sd.Owner()
			if err != nil {
				return "", err
			}
			if sid == nil {
				return "", windows.ERROR_NONE_MAPPED
			}
			s := sid.String()
			if s == "" {
				return "", windows.ERROR_NONE_MAPPED
			}
			return s, nil
		},
		self: func() ([]string, error) {
			tok := windows.GetCurrentProcessToken()
			u, err := tok.GetTokenUser()
			if err != nil {
				return nil, err
			}
			ids := []string{u.User.Sid.String()}
			if tok.IsElevated() {
				admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
				if err == nil {
					if member, err := windows.Token(0).IsMember(admins); err == nil && member {
						ids = append(ids, admins.String())
					}
				}
			}
			return ids, nil
		},
	}
}
