//go:build windows

package repo

import (
	"io/fs"

	"golang.org/x/sys/windows"
)

// hostPlatform reads the owner SID of a path (GetNamedSecurityInfo) and
// compares it with the SID of the process token's user. Git for Windows also
// accepts a path owned by the Administrators group when the process is an
// elevated member of it; self reports that SID in that case only.
func hostPlatform() platform {
	return platform{
		owner: func(path string, _ fs.FileInfo) (string, error) {
			sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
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
			return sid.String(), nil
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
