package main

// Video Task 6 r2, T (blind Task 6 #2 and #3; scoped Task 6 SP5, SCV1): a
// video item the bot does not watch gets Telegram's preview frame of it as
// its picture (its thumbnail, a document's own among them), when it
// downloads within Telegram's documented bound (200 kB) and its markers
// say it is a baseline JPEG of at most 320 px a side, with one frame and
// at most three scans, all checked before anything decodes it; then the
// bot uploads a re-encode of its pixels, never its bytes as downloaded.
// Anything else gets the placeholder.

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"slices"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// progressiveJPEG is a real progressive JPEG (SOF2, six scans), 32×18,
// gray 0x50, that Pillow made (probes/task6-r2/tools/gen_jpegs.py).
var progressiveJPEG = func() []byte {
	data, err := hex.DecodeString("ffd8ffe000104a46494600010100000100010000ffdb004300080606070605080707070909080a0c140d0c0b0b0c" +
		"1912130f141d1a1f1e1d1a1c1c20242e2720222c231c1c2837292c30313434341f27393d38323c2e333432ffc2000b080012002001011100ffc400" +
		"15000101000000000000000000000000000005ffda00080101000000018e003fffc40014100100000000000000000000000000000030ffda00080101" +
		"000105024fffc40014100100000000000000000000000000000030ffda0008010100063f024fffc4001410010000000000000000000000000000003" +
		"0ffda0008010100013f214fffda0008010100000010000fffc40014100100000000000000000000000000000030ffda0008010100013f104fffd9")
	if err != nil {
		panic(err)
	}
	return data
}()

// restartsJPEG is a baseline JPEG, 32×18, gray about 0x33, with a restart
// marker after every MCU (RST0-RST7 in the scan's data), that Pillow made
// (probes/task6-r2/samples/restarts_32x18.jpg).
var restartsJPEG = func() []byte {
	data, err := hex.DecodeString("ffd8ffe000104a46494600010100000100010000ffdb004300080606070605080707070909080a0c140d0c0b0b0c1912130f141d1a1f1e1d" +
		"1a1c1c20242e2720222c231c1c2837292c30313434341f27393d38323c2e333432ffc0000b080012002001011100ffc4001f000001050101" +
		"0101010100000000000000000102030405060708090a0bffc400b5100002010303020403050504040000017d010203000411051221314106" +
		"13516107227114328191a1082342b1c11552d1f02433627282090a161718191a25262728292a3435363738393a434445464748494a535455" +
		"565758595a636465666768696a737475767778797a838485868788898a92939495969798999aa2a3a4a5a6a7a8a9aab2b3b4b5b6b7b8b9ba" +
		"c2c3c4c5c6c7c8c9cad2d3d4d5d6d7d8d9dae1e2e3e4e5e6e7e8e9eaf1f2f3f4f5f6f7f8f9faffdd00040001ffda0008010100003f00f33e" +
		"2bffd0f3227e98afffd1f32affd2f33affd3f32f7affd4f32ebed5ffd5f3235fffd6f32cf5afffd7f33fe135ffd0f331ca8fad7fffd1f333" +
		"f7abffd2f32ee6bfffd9")
	if err != nil {
		panic(err)
	}
	return data
}()

// grayJPEG is a w×h JPEG of gray level y, as Go encodes one: baseline, one
// component, one scan.
func grayJPEG(t *testing.T, w, h int, y byte) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = y
	}
	var out bytes.Buffer
	require.NoError(t, jpeg.Encode(&out, img, nil))
	return out.Bytes()
}

// withComments is data, a JPEG, with comment segments after its SOI that
// hold text, repeated as needed, until the file is size bytes long.
func withComments(t *testing.T, data []byte, text string, size int) []byte {
	t.Helper()
	pad := size - len(data)
	require.GreaterOrEqual(t, pad, 4)
	var segs []byte
	for pad > 0 {
		seg := min(pad, 0xFFFF+2) // a segment: its marker, then a length of at most 0xFFFF that counts itself
		if rest := pad - seg; rest > 0 && rest < 4 {
			seg -= 4 // the last segment needs room for its own marker and length
		}
		n := seg - 4
		segs = append(segs, 0xFF, jpegCOM, byte((n+2)>>8), byte(n+2))
		segs = append(segs, bytes.Repeat([]byte(text), n/len(text)+1)[:n]...)
		pad -= seg
	}
	out := append(slices.Clone(data[:2]), segs...)
	return append(out, data[2:]...)
}

// marker is where JPEG marker code first appears in data, its 0xFF.
func marker(t *testing.T, data []byte, code byte) int {
	t.Helper()
	at := bytes.Index(data, []byte{0xFF, code})
	require.GreaterOrEqual(t, at, 0, "marker 0x%02X", code)
	return at
}

// withScans is data, a JPEG of one scan as Go encodes one, with that scan
// k times.
func withScans(t *testing.T, data []byte, k int) []byte {
	t.Helper()
	sos, eoi := marker(t, data, jpegSOS), len(data)-2
	out := slices.Clone(data[:sos])
	for range k {
		out = append(out, data[sos:eoi]...)
	}
	return append(out, data[eoi:]...)
}

// insertedAfterSOI is data with segment after its SOI.
func insertedAfterSOI(data, segment []byte) []byte {
	return append(append(slices.Clone(data[:2]), segment...), data[2:]...)
}

// uploadedPictures is each upload's JPEG stub saw, decoded, in upload
// order; nil for one that does not decode.
func uploadedPictures(t *testing.T, stub *anthropicStub) []image.Image {
	t.Helper()
	var pics []image.Image
	for _, body := range stub.uploadedBodies() {
		at := bytes.Index(body, []byte{0xFF, 0xD8, 0xFF})
		var img image.Image
		if at >= 0 {
			img, _ = jpeg.Decode(bytes.NewReader(body[at:]))
		}
		pics = append(pics, img)
	}
	return pics
}

// isPicture reports whether img is a w×h picture of about gray level y.
func isPicture(img image.Image, w, h int, y byte) bool {
	if img == nil || img.Bounds().Dx() != w || img.Bounds().Dy() != h {
		return false
	}
	got := color.GrayModel.Convert(img.At(w/2, h/2)).(color.Gray).Y
	return got >= y-4 && got <= y+4
}

// uploadedPicture reports whether some upload of stub's is a w×h picture
// of about gray level y.
func uploadedPicture(t *testing.T, stub *anthropicStub, w, h int, y byte) bool {
	t.Helper()
	return slices.ContainsFunc(uploadedPictures(t, stub), func(img image.Image) bool { return isPicture(img, w, h, y) })
}

// notWatchedItem is a video item of file "v<id>" Telegram says is over the
// download limit, so never asked for, with thumbnail "t<id>" when thumb.
func notWatchedItem(id int, thumb bool) models.Message {
	v := models.Video{Duration: 133, FileSize: 25 << 20}
	if thumb {
		v.Thumbnail = &models.PhotoSize{FileID: fmt.Sprintf("t%d", id), Width: 320, Height: 180}
	}
	return videoMedia(id, "", v)
}

// Scoped Task 6 SP5, adopted with T's bounds: previewOf refuses a JPEG over
// previewEdge on either side by its frame's header, and one cut inside its
// scan; one at the edge passes, re-encoded at its size, and so does the
// placeholder, a 160×90 JPEG. A preview frame is within the sizing rule
// of every image the bot sends: fitImageSize leaves it as it is.
func TestPreview_TheChecksAndThePlaceholder(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		w, h int
		ok   bool
	}{"at the edge, wide": {previewEdge, 8, true}, "at the edge, tall": {8, previewEdge, true},
		"wide": {previewEdge + 1, 8, false}, "tall": {8, previewEdge + 1, false}, "the old bound": {maxImageEdge, 8, false}} {
		t.Run(name, func(t *testing.T) {
			out, err := previewOf(grayJPEG(t, c.w, c.h, 0x40))
			if !c.ok {
				assert.ErrorIs(t, err, errPreviewRefused)
				assert.Nil(t, out)
				return
			}
			require.NoError(t, err)
			img, err := jpeg.Decode(bytes.NewReader(out))
			require.NoError(t, err)
			assert.True(t, isPicture(img, c.w, c.h, 0x40), "its re-encode, at its size")
		})
	}
	noisy := image.NewGray(image.Rect(0, 0, 256, 256))
	for i := range noisy.Pix {
		noisy.Pix[i] = byte(i*7919 + i/3)
	}
	var whole bytes.Buffer
	require.NoError(t, jpeg.Encode(&whole, noisy, &jpeg.Options{Quality: 95}))
	cut := whole.Bytes()[:whole.Len()*9/10]
	_, err := jpeg.DecodeConfig(bytes.NewReader(cut))
	require.NoError(t, err, "the cut leaves the header whole")
	_, err = previewOf(cut)
	assert.ErrorIs(t, err, errPreviewRefused, "cut inside its scan")
	_, err = previewOf(whole.Bytes())
	assert.NoError(t, err, "whole")

	_, err = previewOf(placeholderJPEG())
	assert.NoError(t, err, "the placeholder passes")
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(placeholderJPEG()))
	require.NoError(t, err)
	assert.Equal(t, [2]int{160, 90}, [2]int{cfg.Width, cfg.Height})
	w, h := fitImageSize(previewEdge, previewEdge, maxImageEdge)
	assert.Equal(t, [2]int{previewEdge, previewEdge}, [2]int{w, h})
}

// Blind Task 6 #2: only a baseline frame is decoded. A real progressive
// JPEG (one Go itself would decode) is refused by its markers, as is every
// other kind of frame, a second frame, a scan before its frame, a fourth
// scan (three are a baseline file's most, one per component), a sample
// precision other than 8, any marker a baseline file does not hold, and a
// file with no frame, no scan or no end.
func TestPreview_OnlyABaselineFrameIsDecoded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_, err := jpeg.Decode(bytes.NewReader(progressiveJPEG))
	require.NoError(t, err, "the progressive sample is a JPEG Go decodes")
	require.Equal(t, 1, bytes.Count(progressiveJPEG, []byte{0xFF, 0xC2}), "a progressive frame (SOF2)")
	_, err = previewOf(progressiveJPEG)
	assert.ErrorIs(t, err, errPreviewRefused)
	assert.ErrorContains(t, err, "marker 0xC2")

	base := grayJPEG(t, 32, 18, 0x40)
	sof := marker(t, base, jpegSOF0)
	n := int(base[sof+2])<<8 | int(base[sof+3])
	frame := base[sof : sof+2+n]
	refused := map[string][]byte{
		"not a JPEG":              []byte("<svg>not a jpeg</svg>"),
		"nothing":                 nil,
		"an SOI alone":            {0xFF, 0xD8},
		"no end":                  base[:len(base)-2],
		"two frames":              insertedAfterSOI(base, frame),
		"four scans":              withScans(t, base, 4),
		"no scan":                 append(slices.Clone(base[:marker(t, base, jpegSOS)]), 0xFF, 0xD9),
		"a scan before its frame": insertedAfterSOI(base, base[marker(t, base, jpegSOS):len(base)-2]),
		"a second SOI":            insertedAfterSOI(base, []byte{0xFF, 0xD8}),
		"a DNL segment":           insertedAfterSOI(base, []byte{0xFF, 0xDC, 0x00, 0x04, 0x00, 0x12}),
		"a DAC segment":           insertedAfterSOI(base, []byte{0xFF, 0xCC, 0x00, 0x04, 0x00, 0x00}),
		"a TEM marker":            insertedAfterSOI(base, []byte{0xFF, 0x01}),
	}
	for _, code := range []byte{0xC1, 0xC2, 0xC3, 0xC5, 0xC9, 0xCA, 0xCB, 0xCF} {
		patched := slices.Clone(base)
		patched[sof+1] = code
		refused[fmt.Sprintf("a frame of marker 0x%02X", code)] = patched
	}
	twelveBit := slices.Clone(base)
	twelveBit[sof+4] = 12
	refused["12-bit samples"] = twelveBit
	for name, data := range refused {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, previewMarkers(data), errPreviewRefused, "by its markers, before any decode")
			_, err := previewOf(data)
			assert.ErrorIs(t, err, errPreviewRefused)
		})
	}
	for k := 1; k <= previewMaxScans; k++ {
		assert.NoError(t, previewMarkers(withScans(t, base, k)), "%d scans", k)
	}
	require.Positive(t, bytes.Count(restartsJPEG, []byte{0xFF, jpegRST0}), "restart markers in its scan")
	out, err := previewOf(restartsJPEG)
	require.NoError(t, err, "a restart interval and its markers, a baseline file's")
	img, err := jpeg.Decode(bytes.NewReader(out))
	require.NoError(t, err)
	assert.True(t, isPicture(img, 32, 18, 0x33))
	padded := withComments(t, base, "COMMENT", 70_000)
	assert.NoError(t, previewMarkers(padded), "comments, a baseline file's, longer than one segment holds")
}

// Blind Task 6 P3 inverted (#3): a not-watched item's preview frame is
// re-encoded before its upload: what followed its end and what its
// comments held never reach the Files API, and its picture is its pixels,
// at its size. A 1568² thumbnail, which the old check let through, is over
// the bound now: the placeholder.
func TestPreview_TheUploadIsAReencode(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	trailing, comment := []byte("SENDER-CHOSEN-TRAILING-BYTES"), "SENDER-CHOSEN-COMMENT"
	for _, c := range []struct {
		name        string
		w, h        int
		placeholder bool
	}{{"within the bounds", 320, 180, false}, {"1568², as the blind check's", 1568, 1568, true}} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _, files, _ := albumBot(t)
			raw := withComments(t, grayJPEG(t, c.w, c.h, 0x30), comment, len(grayJPEG(t, c.w, c.h, 0x30))+200)
			files.put("t41", append(raw, trailing...))
			sendAlbum(t, b, stub, albumOf(true, 41, notWatchedItem(41, true)))

			for _, body := range stub.uploadedBodies() {
				assert.False(t, bytes.Contains(body, trailing), "nothing after its end is sent on")
				assert.False(t, bytes.Contains(body, []byte(comment)), "nor its comments")
			}
			assert.Equal(t, !c.placeholder, uploadedPicture(t, stub, c.w, c.h, 0x30), "its pixels, at its size")
			assert.Equal(t, c.placeholder, uploadedWith(stub, placeholderJPEG()), "or the placeholder")
			assert.Zero(t, files.gotten("v41"), "the video itself is never asked for")
			requireJobsFree(t, b)
		})
	}
}

// T's bounds end to end: a thumbnail over 320 px a side, one over 200 kB
// (refused by its download), and a progressive one get the placeholder;
// one of 199 kB within the bounds is used.
func TestPreview_AThumbnailOutsideTheBoundsGetsThePlaceholder(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name string
		data func(t *testing.T) []byte
		used bool
	}{
		{"321 px wide", func(t *testing.T) []byte { return grayJPEG(t, previewEdge+1, 180, 0x30) }, false},
		{"321 px tall", func(t *testing.T) []byte { return grayJPEG(t, 180, previewEdge+1, 0x30) }, false},
		{"201 kB", func(t *testing.T) []byte { return withComments(t, grayJPEG(t, 320, 180, 0x30), "x", 201_000) }, false},
		{"progressive", func(*testing.T) []byte { return progressiveJPEG }, false},
		{"199 kB", func(t *testing.T) []byte { return withComments(t, grayJPEG(t, 320, 180, 0x30), "x", 199_000) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _, files, _ := albumBot(t)
			files.put("t41", c.data(t))
			sendAlbum(t, b, stub, albumOf(true, 41, notWatchedItem(41, true)))

			assert.Equal(t, c.used, uploadedPicture(t, stub, 320, 180, 0x30), "the thumbnail, re-encoded")
			assert.Equal(t, !c.used, uploadedWith(stub, placeholderJPEG()), "or the placeholder")
			requireJobsFree(t, b)
		})
	}
}

// Scoped Task 6 SCV1: a video file's (a document's) own thumbnail is its
// preview frame: an album of two video documents the bot does not watch
// gets each its own thumbnail, re-encoded, as its picture, in item order.
func TestPreview_ADocumentItemsOwnThumbnailIsUsed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, _ := albumBot(t)
	doc := func(id int) models.Message {
		return models.Message{Document: &models.Document{FileID: fmt.Sprintf("v%d", id), MimeType: "video/mp4", FileSize: 25 << 20,
			Thumbnail: &models.PhotoSize{FileID: fmt.Sprintf("t%d", id), Width: 64, Height: 36}}}
	}
	files.put("t41", grayJPEG(t, 64, 36, 0x20))
	files.put("t42", grayJPEG(t, 64, 36, 0x90))
	sendAlbum(t, b, stub, albumOf(true, 41, doc(41)), albumOf(true, 42, doc(42)))

	pics := uploadedPictures(t, stub)
	require.Len(t, pics, 2)
	assert.True(t, isPicture(pics[0], 64, 36, 0x20), "the first document's own thumbnail")
	assert.True(t, isPicture(pics[1], 64, 36, 0x90), "the second's")
	assert.False(t, uploadedWith(stub, placeholderJPEG()), "no placeholder")
	row := albumRowOf(t, b, shopChat, 41)
	assert.Equal(t, []string{"[Video file 25 MB: not watched — over the 20 MB limit]", "[Video file 25 MB: not watched — over the 20 MB limit]"},
		row.ImageLabels)
	assert.Zero(t, files.gotten("v41")+files.gotten("v42"), "neither file is asked for")
	requireJobsFree(t, b)
}

// segmentMarkers is where each marker after data's SOI begins, its 0xFF,
// outside the scans' data: by each segment's length, each scan's data
// skipped as previewMarkers skips it (scanEnd).
func segmentMarkers(data []byte) []int {
	var at []int
	for i := 2; i+1 < len(data) && data[i] == 0xFF; {
		at = append(at, i)
		code := data[i+1]
		if code == jpegEOI || i+3 >= len(data) {
			break
		}
		i += 2 + (int(data[i+2])<<8 | int(data[i+3]))
		if code == jpegSOS {
			i = scanEnd(data, i)
		}
	}
	return at
}

// withFillBytes is data with k fill bytes (0xFF) before each of its
// markers after the SOI.
func withFillBytes(data []byte, k int) []byte {
	out := slices.Clone(data[:2])
	prev := 2
	for _, m := range segmentMarkers(data) {
		out = append(out, data[prev:m]...)
		out = append(out, bytes.Repeat([]byte{0xFF}, k)...)
		prev = m
	}
	return append(out, data[prev:]...)
}

// Scoped Task 6 r2 ST1's fill bytes and short segments (T; round 3): a
// marker may come after any number of fill bytes (0xFF), as the JPEG
// standard lets an encoder pad: a file with three before every marker is a
// baseline file, accepted and re-encoded at its size. A segment whose
// length is 0 or 1, shorter than the two bytes of the length itself, is
// refused by the markers, with no panic.
func TestPreview_FillBytesAndSegmentsShorterThanTheirLength(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	base := grayJPEG(t, 48, 32, 0x50)
	marks := segmentMarkers(base)
	require.GreaterOrEqual(t, len(marks), 4, "the tables, the frame, the scan and the end")
	filled := withFillBytes(base, 3)
	require.Equal(t, len(base)+3*len(marks), len(filled))
	require.NoError(t, previewMarkers(filled), "fill bytes before every marker")
	out, err := previewOf(filled)
	require.NoError(t, err)
	img, err := jpeg.Decode(bytes.NewReader(out))
	require.NoError(t, err)
	assert.True(t, isPicture(img, 48, 32, 0x50), "re-encoded at its size")

	sof := marker(t, base, jpegSOF0)
	for _, n := range []byte{0, 1} {
		t.Run(fmt.Sprintf("a segment of length %d", n), func(t *testing.T) {
			data := append(append(slices.Clone(base[:sof]), 0xFF, jpegCOM, 0x00, n), base[sof:]...)
			var err error
			require.NotPanics(t, func() { err = previewMarkers(data) })
			assert.ErrorIs(t, err, errPreviewRefused)
			assert.ErrorContains(t, err, fmt.Sprintf("a segment of %d bytes", n))
			require.NotPanics(t, func() { _, err = previewOf(data) })
			assert.ErrorIs(t, err, errPreviewRefused)
		})
	}
}
