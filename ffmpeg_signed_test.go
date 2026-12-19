package main

// I-8 (U-2): signedSeconds writes a zero of either sign as "+0.000000", so
// a sheet's filter of a video that starts at 0, its sheet from 0, shifts its
// frames by "PTS+0.000000", never "PTS+-0.000000": sheetFilter's
// -(origin+start) is -0 there.

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSignedSeconds_AZeroOfEitherSignIsPlusZero(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, "+0.000000", signedSeconds(math.Copysign(0, -1)), "-0")
	assert.Equal(t, "+0.000000", signedSeconds(0), "+0")
	assert.Equal(t, "+1.500000", signedSeconds(1.5))
	assert.Equal(t, "-1.500000", signedSeconds(-1.5))
}

func TestPlanSheet_AVideoThatStartsAt0IsShiftedByPlusZero(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	probe := mediaProbe{Format: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264", Duration: 37, Width: 720, Height: 1280}
	for name, spec := range map[string]sheetSpec{
		"a sheet from 0": {Start: 0, End: 12, Frames: 12, MaxEdge: maxImageEdge},
		"a frame at 0":   {Start: 0, Frames: 1, MaxEdge: maxImageEdge},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := planSheet(probe, spec)
			require.NoError(t, err)
			require.Zero(t, p.origin+p.start, "the video starts at 0, the sheet from 0")
			filter := sheetFilter(p, "")
			assert.NotContains(t, filter, "+-", filter)
			assert.True(t, strings.HasPrefix(filter, "setpts=PTS+0.000000/TB,"), filter)
		})
	}
}
