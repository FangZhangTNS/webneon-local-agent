package shellbridge

import (
	"strings"
	"testing"
)

func TestRecycleGuardMatchesOpencodeRecycleOnly(t *testing.T) {
	// Every blocked case from opencode recycle-only/matcher.test.ts.
	blocked := []string{
		"rm -rf build",
		"rm build/foo.txt",
		"cd x && rm -rf y",
		"sudo rm -rf /tmp/x",
		"sudo -u root rm -rf /tmp/x",
		"FOO=1 rm x",
		"timeout 5 rm -rf x",
		"find . -name '*.tmp' -exec rm {} +",
		"find . -name '*.tmp' -delete",
		"ls | xargs rm -f",
		`del /f /q C:\tmp\a.txt`,
		`rd /s /q C:\tmp\x`,
		`Remove-Item -Recurse -Force .\src`,
		`ri -Recurse .\src`,
		`Get-ChildItem .\x | Remove-Item`,
		"[System.IO.File]::Delete('x')",
		"[System.IO.Directory]::Delete('x')",
		`python -c "import shutil; shutil.rmtree('x')"`,
		`node -e "require('fs').rmSync('x',{recursive:true})"`,
		`bash -c "rm -rf x"`,
		`pwsh -Command "Remove-Item x -Force"`,
		"cmd /c del x",
		"cmd /k del x",
		`del/f/q C:\victim.txt`,
		`rd/s/q C:\victim_dir`,
		"Clear-RecycleBin -Force",
		"powershell -EncodedCommand ABCDEF",
		"powershell -enc ABCDEF",
		"pwsh -ec ABCDEF",
		"pwsh -e SQBFAFgA",
		"pwsh -en SQBFAFgA",
		"pwsh -encoded SQBFAFgA",
		`pwsh -co "Remove-Item -Force foo"`,
		"pwsh -Command:sudo rm -rf /tmp/victim",
		`pwsh -NoProfile -ExecutionPolicy Bypass -Command "Remove-Item -Recurse -Force C:\victim"`,
		`powershell -WindowStyle Hidden -Command "rm -rf /tmp/x"`,
		`bash -lc "rm -rf /tmp/victim"`,
		`bash -xc "rm -rf /tmp/victim"`,
		`python -W ignore -c "import os; os.remove('victim.txt')"`,
		`python -c "import os; x = os.remove('victim.txt')"`,
		`python -c "import os; x=os.remove('victim.txt')"`,
		`node -r fs -e "fs.rmSync('victim.txt')"`,
		`node -e "const r=fs.rmSync('victim.txt')"`,
		`node -e "await fs.promises.rm('victim.txt')"`,
		`echo "$(rm -rf /tmp/victim)"`,
		`Write-Host "$(Remove-Item -Force C:\victim)"`,
		"echo `rm -rf /tmp/victim`",
		"echo \"`rm -rf /tmp/victim`\"",
		`echo "C:\dir\" ; Remove-Item -Recurse -Force C:\victim`,
		"sudo find . -name '*.tmp' -delete",
		"env find . -delete",
		"timeout 10 find . -delete",
		"ls | xargs -p rm -f",
		`env -S "rm -rf /"`,
		`r\m -rf build`,
		"Remove-`Item -Force x",
		`iex "Remove-Item -Force x"`,
		"Add-Type -AssemblyName Microsoft.VisualBasic; [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile('x','OnlyErrorDialogs','SendToRecycleBin'); rm -rf target",
		"[Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile('x','OnlyErrorDialogs','DeletePermanently'); echo SendToRecycleBin",
		`[Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile('C:\SendToRecycleBin\victim.txt','OnlyErrorDialogs','DeletePermanently')`,
		"[Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile('x', $(rm -rf y), 'SendToRecycleBin')",
		`[Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile("$(rm -rf y)", 'OnlyErrorDialogs', 'SendToRecycleBin')`,
	}

	for _, cmd := range blocked {
		hit := FindBlockedDelete(cmd)
		if hit == nil {
			t.Errorf("expected BLOCKED for %q, got nil", cmd)
			continue
		}
		errMsg := FormatBlockedDeleteError(hit)
		if !strings.Contains(errMsg, "SAFE_DELETE_GUARD") || !strings.Contains(errMsg, "trash") {
			t.Errorf("unexpected error message for %q: %q", cmd, errMsg)
		}
		if strings.Contains(strings.ToLower(errMsg), ".py") || strings.Contains(strings.ToLower(errMsg), "bypass") {
			t.Errorf("error message must not hint at workarounds: %q", errMsg)
		}
	}

	// Every allowed case from opencode recycle-only/matcher.test.ts + false-positive regressions.
	allowed := []string{
		`grep -r "rm " src`,
		"echo rm foo",
		"Get-Content rm.txt",
		`Select-String -Pattern "Remove-Item" -Path a.ps1`,
		`git commit -m "remove unused rm logic"`,
		"cat README.md | grep delete",
		"Add-Type -AssemblyName Microsoft.VisualBasic; [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile('x','OnlyErrorDialogs','SendToRecycleBin')",
		"Add-Type -AssemblyName Microsoft.VisualBasic; [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteDirectory('x','OnlyErrorDialogs','SendToRecycleBin')",
		`powershell -Command "[Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile('a.txt','OnlyErrorDialogs','SendToRecycleBin')"`,
		"trash build/foo.txt",
		"gio trash x",
		`Get-ChildItem | Where-Object { $_.Name -like "rm*" }`,
		`python -c "import os; print(os.listdir('.'))"`,
		"npm run build",
		`ls *.md | xargs grep "del "`,
		`Write-Host "Remove-Item is blocked"`,
		"make rm",
		"bash script.sh",
		"echo 'closing the rm gate' >> notes.md",
		// Regression: non-filesystem .delete() APIs and benign interpreter pipes must NEVER be false-positives.
		`node -e "const map = new Map(); map.delete('k')"`,
		`node -e "const set = new Set([1]); set.delete(id)"`,
		`python3 -c "import requests; requests.delete(url)"`,
		`node -e "headers.delete('x-token')"`,
		"map.delete('k')",
		"set.delete(id)",
		"requests.delete(url)",
		"headers.delete('x')",
		"git diff | python3",
		`git log | python3 -c "import sys; print(len(sys.stdin.read()))"`,
		`python3 -c "xs = [1, 2]; xs.remove(1); print(xs)"`,
		"git status -s",
		"go test ./...",
	}

	for _, cmd := range allowed {
		if hit := FindBlockedDelete(cmd); hit != nil {
			t.Errorf("expected ALLOWED for %q, got blocked (%+v)", cmd, hit)
		}
	}
}
