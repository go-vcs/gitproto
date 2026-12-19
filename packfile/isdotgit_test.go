// SPDX-License-Identifier: BSD-3-Clause

package packfile

import "testing"

func TestIsDotGitExported(t *testing.T) {
	for _, n := range []string{".git", ".GIT", ".Git", "git~1", "GIT~1", ".git ", ".git.", ".git\u200c", ".gi\u200ct"} {
		if !IsDotGit(n) {
			t.Errorf("%q: not recognised", n)
		}
	}
	for _, n := range []string{"", ".gitignore", ".gitmodules", "git", ".gi", "x.git", "git~2"} {
		if IsDotGit(n) {
			t.Errorf("%q: wrongly recognised", n)
		}
	}
}
