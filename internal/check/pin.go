package check

import (
	"fmt"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

// RuleThinEntryInvalid flags missing, empty, non-regular, or extraneous files under
// .agents/skills/mdf/ when symmetric pinning is active on the candidate tree.
const RuleThinEntryInvalid Rule = "thin_entry.invalid"

var managedThinEntryPaths = []string{
	".agents/skills/mdf/SKILL.md",
	".agents/skills/mdf/agents/openai.yaml",
	".agents/skills/mdf/boot.sh",
}

// checkSymmetricPinAndThinEntry inspects TargetTree in O(1) when unpinned (1 map lookup,
// 0 ForEachPrefix, 0 ReadBlob). When pinning is active on either config or the thin entry script,
// it validates symmetric pin anchors via config.ValidateSymmetricPin (returning ERR_PIN_MISMATCH)
// and enforces the 3-file managed thin entry whitelist on TargetTree.
func checkSymmetricPinAndThinEntry(in Input) ([]Finding, error) {
	shEntry, shOK := in.TargetTree.Get(".agents/skills/mdf/boot.sh")

	pinActive := in.Config.MDFVersion != "" || in.Config.MDFChecksumsSHA256 != "" || shOK
	if !pinActive {
		return nil, nil
	}

	var thin config.ThinEntryState
	var shData []byte

	if shOK {
		thin.BootShPresent = true
		if !factindex.IsRegularMode(shEntry.Mode) {
			thin.BootShNonRegular = true
		} else {
			if in.ReadBlob == nil {
				return nil, errcode.New(errcode.ErrInternal, "check: nil BlobReader for boot.sh")
			}
			data, err := in.ReadBlob(".agents/skills/mdf/boot.sh")
			if err != nil {
				return nil, errcode.Wrap(errcode.ErrInternal, "read .agents/skills/mdf/boot.sh", err)
			}
			shData = data
			ver, sum, ok := config.ExtractBootShPin(string(data))
			if ok {
				thin.BootShVersion = ver
				thin.BootShChecksums = sum
			} else {
				thin.BootShInvalidAnchor = true
			}
		}
	}

	if err := config.ValidateSymmetricPin(in.Config, thin); err != nil {
		return nil, err
	}

	var findings []Finding
	seen := make(map[string]struct{}, len(managedThinEntryPaths))
	var readErr error

	in.TargetTree.ForEachPrefix(".agents/skills/mdf", func(p string, e gitprobe.TreeEntry) {
		if readErr != nil {
			return
		}
		if !scope.IsManagedThinEntryPath(p) {
			findings = append(findings, Finding{
				Rule:    RuleThinEntryInvalid,
				Path:    p,
				Message: "unexpected file under .agents/skills/mdf/ while pinning is active (only SKILL.md, agents/openai.yaml, and boot.sh are allowed)",
			})
			return
		}
		seen[p] = struct{}{}
		if !factindex.IsRegularMode(e.Mode) {
			findings = append(findings, Finding{
				Rule:    RuleThinEntryInvalid,
				Path:    p,
				Message: "managed thin entry path must be a regular file",
			})
			return
		}
		var data []byte
		switch p {
		case ".agents/skills/mdf/boot.sh":
			data = shData
		default:
			if in.ReadBlob == nil {
				readErr = errcode.New(errcode.ErrInternal, fmt.Sprintf("check: nil BlobReader for %s", p))
				return
			}
			var err error
			data, err = in.ReadBlob(p)
			if err != nil {
				readErr = errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read %q", p), err)
				return
			}
		}
		if len(data) == 0 {
			findings = append(findings, Finding{
				Rule:    RuleThinEntryInvalid,
				Path:    p,
				Message: "managed thin entry file must not be empty",
			})
		}
	})
	if readErr != nil {
		return nil, readErr
	}

	for _, req := range managedThinEntryPaths {
		if _, ok := seen[req]; !ok {
			findings = append(findings, Finding{
				Rule:    RuleThinEntryInvalid,
				Path:    req,
				Message: "missing required managed thin entry file while pinning is active",
			})
		}
	}

	return findings, nil
}
