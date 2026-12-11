package supplychain

// Stage is one step in the supply-chain pipeline.
type Stage string

const (
	// StageSourceScan runs gitleaks over the source tree.
	StageSourceScan Stage = "source-scan"
	// StageBuild builds the image.
	StageBuild Stage = "build"
	// StageSBOM runs Syft.
	StageSBOM Stage = "sbom"
	// StageImageScan runs Trivy.
	StageImageScan Stage = "image-scan"
	// StageSign runs cosign.
	StageSign Stage = "sign"
	// StagePublish pushes the image by digest.
	StagePublish Stage = "publish"
	// StageAttest records the provenance/SBOM attestation.
	StageAttest Stage = "attest"
)

// StageOrder is the fixed pipeline order.
var StageOrder = []Stage{
	StageSourceScan,
	StageBuild,
	StageSBOM,
	StageImageScan,
	StageSign,
	StagePublish,
	StageAttest,
}

func stageIndex(s Stage) int {
	for i, candidate := range StageOrder {
		if candidate == s {
			return i
		}
	}
	return -1
}

// Valid reports whether the stage is known.
func (s Stage) Valid() bool { return stageIndex(s) >= 0 }

// Before reports whether s runs before other.
func (s Stage) Before(other Stage) bool {
	a, b := stageIndex(s), stageIndex(other)
	return a >= 0 && b >= 0 && a < b
}

// StageBlocksPublish reports whether a stage failure blocks publish under the
// current policy. Only enforce mode blocks; report/warn record the failure.
func (p Policy) StageBlocksPublish(stage Stage) bool {
	if p.Mode != ModeEnforce {
		return false
	}
	switch stage {
	case StageSourceScan:
		return p.Secrets.BlockOnFind
	case StageSBOM:
		return p.Require.SBOM
	case StageImageScan:
		return true
	case StageSign:
		return p.Require.Signature
	case StageAttest:
		return p.Require.Provenance
	default:
		return false
	}
}
