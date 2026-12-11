package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// asIfANewProcess makes the test's next use of a video jobs' directory
// (videoJobsDir) find none this process made, as a new process's would:
// the directories made so far stay where they are, the process's record of
// them is put back when the test ends.
func asIfANewProcess(t *testing.T) {
	t.Helper()
	videoJobsParents.Lock()
	prev := videoJobsParents.made
	videoJobsParents.made = make(map[string]string)
	videoJobsParents.Unlock()
	t.Cleanup(func() {
		videoJobsParents.Lock()
		videoJobsParents.made = prev
		videoJobsParents.Unlock()
	})
}

// jobsDirName is the name install's video jobs' directories begin with,
// followed by "-" and a random suffix (videoJobsDir).
func jobsDirName(install string) string { return "tgbot-" + install + "-video-jobs" }

// staleDir makes dir holding a download (jobDirWith) and dates it an hour
// ago, past staleVideoJobAge; it returns the download's path.
func staleDir(t *testing.T, dir string) string {
	t.Helper()
	p := jobDirWith(t, dir)
	old := time.Now().Add(-2 * staleVideoJobAge)
	require.NoError(t, os.Chtimes(dir, old, old))
	return p
}

// HC2-26 (blind Task 5 r2 M4): the install's video jobs' directory is the
// process's own, made under a random name in the temp directory
// (tgbot-<install>-video-jobs-<random>), mode 0700 and the bot's own, and
// used as it is after; a new process makes a new one, the earlier one left
// to the sweep; one that went is made again under a new random name, never
// by the name it had (one no longer the bot's own:
// TestVideoJobsDir_RefusesOneNotOfItsOwn).
func TestVideoJobsDir_IsNewEachStartAndMadeAgainUnderANewName(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	root := useVideoTempRoot(t)
	asIfANewProcess(t)
	const install = "0123456789abcdef"
	first, info, err := videoJobsDir(install)
	require.NoError(t, err)
	assert.Equal(t, root, filepath.Dir(first), "in the temp directory")
	assert.True(t, strings.HasPrefix(filepath.Base(first), jobsDirName(install)+"-"), first)
	assert.Greater(t, len(filepath.Base(first)), len(jobsDirName(install)+"-"), "a random suffix")
	assert.NoError(t, ownVideoJobsDir(info), "a directory of the bot's own")
	if !onWindows() {
		assert.Equal(t, fs.ModeDir|0o700, info.Mode())
	}
	again, _, err := videoJobsDir(install)
	require.NoError(t, err)
	assert.Equal(t, first, again, "used as it is")
	assert.Equal(t, first, videoJobsParent(install), "the process's own")

	asIfANewProcess(t)
	second, _, err := videoJobsDir(install)
	require.NoError(t, err)
	assert.NotEqual(t, first, second, "a new process makes a new one")
	assert.DirExists(t, first, "the earlier one is left to the sweep")

	require.NoError(t, os.Remove(second))
	third, _, err := videoJobsDir(install)
	require.NoError(t, err)
	assert.NotEqual(t, second, third, "one that went is made again under a new name")
	assert.True(t, gone(second), "never by the name it had")
}

// HC2-26: a job's directory is tried under another random name while one
// is taken (here the first name given is), and a job whose every try finds
// its name taken fails, after videoJobDirTries, rather than trying for
// ever.
func TestNewVideoJobDir_TriesAnotherNameWhileOneIsTaken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	useVideoTempRoot(t)
	asIfANewProcess(t)
	const install = "0123456789abcdef"
	parent, _, err := videoJobsDir(install)
	require.NoError(t, err)
	taken := filepath.Join(parent, "video-job-taken")
	download := jobDirWith(t, taken)
	prev := newVideoJobDirName
	t.Cleanup(func() { newVideoJobDirName = prev })
	tries := 0
	newVideoJobDirName = func() string {
		tries++
		if tries == 1 {
			return "video-job-taken"
		}
		return prev()
	}

	dir, err := newVideoJobDir(install)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.remove(); dir.close() })
	assert.Equal(t, 2, tries)
	assert.NotEqual(t, taken, dir.path)
	assert.FileExists(t, download, "the taken one is left as it is")

	tries = 0
	newVideoJobDirName = func() string { tries++; return "video-job-taken" }
	_, err = newVideoJobDir(install)
	assert.ErrorIs(t, err, fs.ErrExist)
	assert.Equal(t, videoJobDirTries, tries)
}

// HC2-26 (M5, through the seam): the jobs' directory a job opens to make
// its own in must be the one checked. Here the open (openVideoJobsRoot)
// gives another directory, as a swap between the check and the open would:
// nothing is made in it, the job's directory is refused, and its video is
// "could not be processed", the cause logged.
func TestNewVideoJobDir_RefusesAJobsDirectoryThatChangedAsItWasOpened(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	standInVideoTools(t)
	other := t.TempDir()
	prev := openVideoJobsRoot
	t.Cleanup(func() { openVideoJobsRoot = prev })
	openVideoJobsRoot = func(string) (*os.Root, error) { return os.OpenRoot(other) }

	_, err := newVideoJobDir(b.install)
	assert.ErrorIs(t, err, errVideoJobsDirChanged)
	files.put("v51", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(51, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	entries, err := os.ReadDir(other)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is made in the directory opened")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 51, Note: "[Video 0:05: not watched — could not be processed]"}},
		rowOf(t, b, chatKey(ownerChat), 51).MediaNotes)
	assert.Zero(t, files.gotten("v51"), "refused before its download")
	assert.Contains(t, logged.String(), "not watched: its temp directory: the video jobs' directory ")
	assert.Contains(t, logged.String(), ": it changed as it was opened")
	assert.Len(t, stub.requestBetas(), 1, "the note is answered")
	requireJobsFree(t, b)
}

// notADirectoryCause is the cause logged for a temp directory that is a
// file, path: on Unix the walk of its path refuses it (videoTempRefused,
// D1 round 2's R2-2); on Windows, which checks no temp path, the making
// of the jobs' directory in it fails.
func notADirectoryCause(path string) string {
	if onWindows() {
		return "making the video jobs' directory: "
	}
	return "the temp directory " + path + ": " + path + " is not a directory"
}

// HC2-26: a temp directory where no video jobs' directory can be made
// (here a file) fails each video job before its download, "could not be
// processed", the cause logged; nothing falls back elsewhere.
func TestVideoJob_ATempDirectoryNoneCanBeMadeInIsCouldNotBeProcessed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	standInVideoTools(t)
	notADir := filepath.Join(videoTempRoot, "tmp")
	require.NoError(t, os.WriteFile(notADir, []byte("not a directory"), 0o600))
	videoTempRoot = notADir // videoTurnBot's useVideoTempRoot puts it back

	files.put("v54", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(54, "SECRET", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	assert.Equal(t, []MediaNote{{TelegramMessageID: 54, Note: "[Video 0:05: not watched — could not be processed]"}},
		rowOf(t, b, chatKey(ownerChat), 54).MediaNotes)
	assert.Zero(t, files.gotten("v54"), "refused before its download")
	assert.Contains(t, logged.String(), "not watched: its temp directory: "+notADirectoryCause(notADir))
	assert.NotContains(t, logged.String(), "SECRET")
	assert.Empty(t, videoJobsParent(b.install), "none was made")
	assert.Len(t, stub.requestBetas(), 1, "the note is answered")
	requireJobsFree(t, b)
}

// HC2-26 (M5): the download is written through the job's directory's
// os.Root as a new file, with O_EXCL: a "media" there already is never
// written over or through; the write fails.
func TestVideoJobDir_TheWriteRefusesAMediaThereAlready(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	useVideoTempRoot(t)
	job, err := b.takeVideoJob(context.Background(), chatKey(ownerChat), 78, videoPerson{id: owner.ID})
	require.NoError(t, err)
	t.Cleanup(job.end)
	require.NoError(t, job.makeDir())
	planted := filepath.Join(job.dir.path, videoDownloadName)
	require.NoError(t, os.WriteFile(planted, []byte("planted"), 0o600))

	_, err = job.writeDownload([]byte("SECRET video bytes"))
	assert.ErrorIs(t, err, fs.ErrExist)
	data, err := os.ReadFile(planted)
	require.NoError(t, err)
	assert.Equal(t, "planted", string(data), "never written over")
}

// swapJobDir moves the video job's directory away (to <path>-moved) and
// puts another in its place: a link to target where with is "link" (false
// where none can be made), a plain new directory otherwise. It returns the
// directory moved's path.
func swapJobDir(t *testing.T, path, with, target string) (string, bool) {
	t.Helper()
	moved := path + "-moved"
	require.NoError(t, os.Rename(path, moved))
	t.Cleanup(func() { _ = os.RemoveAll(moved) })
	if with == "link" {
		return moved, dirLink(t, target, path)
	}
	require.NoError(t, os.Mkdir(path, 0o700))
	return moved, true
}

// HC2-26 (M5, its probe L6 written again): a job's directory renamed away,
// and a link to a victim's directory put in its place, between the
// directory's making and the download's write. The bytes land in the
// directory made, wherever it went (its os.Root), never through the link:
// the victim's file stays as it was. The path the tools would be given
// then names the victim's, not the file written, so the write fails
// (the post-write check) and no tool reads it. Where no link can be made
// (Windows makes a junction), the test skips.
func TestVideoJobDir_ASwapForALinkWritesNothingThroughIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	useVideoTempRoot(t)
	job, err := b.takeVideoJob(context.Background(), chatKey(ownerChat), 79, videoPerson{id: owner.ID})
	require.NoError(t, err)
	t.Cleanup(job.end)
	require.NoError(t, job.makeDir())
	victim := t.TempDir()
	victimFile := filepath.Join(victim, videoDownloadName)
	require.NoError(t, os.WriteFile(victimFile, []byte("the victim's own"), 0o600))
	moved, linked := swapJobDir(t, job.dir.path, "link", victim)
	if !linked {
		t.Skip("no link to a directory can be made here")
	}

	_, err = job.writeDownload([]byte("the sender's bytes"))
	assert.ErrorContains(t, err, "its path no longer names the file written")
	data, err := os.ReadFile(victimFile)
	require.NoError(t, err)
	assert.Equal(t, "the victim's own", string(data), "the victim is untouched")
	written, err := os.ReadFile(filepath.Join(moved, videoDownloadName))
	require.NoError(t, err)
	assert.Equal(t, "the sender's bytes", string(written), "the bytes land in the directory made")
	entries, err := os.ReadDir(victim)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "nothing else lands in the victim's directory")

	job.workDone()
	assert.FileExists(t, victimFile, "the job's removal takes the link, never what it leads to")
}

// HC2-26 (the post-write check): a video whose job's directory is swapped
// for another plain directory during its download (no link needed) is
// written into the directory made, but the path the tools would be given
// names nothing written: the video is not watched, "could not be
// processed", as a failed download is, with one line saying why, and
// nothing is written into the directory now at its path.
func TestVideoJob_AVideoWhosePathNoLongerNamesTheFileWrittenIsNotWatched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	tools := standInVideoTools(t)
	files.put("v52", standInClip)
	release := files.holdFile(t, "v52")
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, privateVideo(52, "", models.Video{Duration: 5}))
	}()
	await(t, files.entered, "the download")
	dirs := videoJobDirs()
	require.Len(t, dirs, 1, "the job's directory, made before its download")
	moved, _ := swapJobDir(t, dirs[0], "plain", "")
	release()
	await(t, done, "the update")
	waitAllIdle(t, b)

	assert.Equal(t, []MediaNote{{TelegramMessageID: 52, Note: "[Video 0:05, 0.1 MB: not watched — could not be processed]"}},
		rowOf(t, b, chatKey(ownerChat), 52).MediaNotes)
	assert.Zero(t, tools.probes.Load(), "no tool reads it")
	assert.Equal(t, 1, strings.Count(logged.String(), "not watched: writing its download: its path no longer names the file written"), "one line")
	written, err := os.ReadFile(filepath.Join(moved, videoDownloadName))
	require.NoError(t, err)
	assert.Equal(t, standInClip, written, "the download landed in the directory made")
	assert.True(t, gone(dirs[0]), "the job's removal takes what is at its path")
	assert.Len(t, stub.requestBetas(), 1, "the note is answered")
	requireJobsFree(t, b)
}

// HC2-26, the sweep: it looks at every video jobs' directory of the
// install's in the temp directory. An earlier process's (a random name of
// its own) and an earlier install's of the fixed name
// (tgbot-<install>-video-jobs) each lose their stale job's directory and,
// once empty and themselves stale, go too. It leaves: this process's own
// (however empty and old), a young earlier one, an old one that still
// holds a young job's directory, another install's, a link of such a name
// (never followed: its target's stale job stays) and a file of one. It
// logs one line, counts only, never a name: as information, the link and
// the file counted as names not the bot's own (R2-5).
func TestSweepStaleVideoJobs_TakesTheEarlierJobsDirectoriesOfTheInstall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	root := videoTempRoot
	logged := captureInfo(t)
	errs := captureErrors(t)
	asIfANewProcess(t)
	name := jobsDirName(b.install)
	old := time.Now().Add(-2 * staleVideoJobAge)
	stamp := func(p string) { require.NoError(t, os.Chtimes(p, old, old)) }

	earlier := filepath.Join(root, name+"-1111")
	earlierJob := staleDir(t, filepath.Join(earlier, "video-job-a"))
	stamp(earlier)
	legacy := filepath.Join(root, name)
	legacyJob := staleDir(t, filepath.Join(legacy, "video-job-b"))
	stamp(legacy)
	young := filepath.Join(root, name+"-2222")
	require.NoError(t, os.Mkdir(young, 0o700))
	busy := filepath.Join(root, name+"-3333")
	busyJob := jobDirWith(t, filepath.Join(busy, "video-job-young"))
	stamp(busy)
	otherInstall := filepath.Join(root, jobsDirName("fedcba9876543210")+"-4444")
	require.NoError(t, os.Mkdir(otherInstall, 0o700))
	otherJob := staleDir(t, filepath.Join(otherInstall, "video-job-c"))
	stamp(otherInstall)
	target := t.TempDir()
	targetJob := staleDir(t, filepath.Join(target, "video-job-d"))
	linked := dirLink(t, target, filepath.Join(root, name+"-link"))
	t.Logf("a link to a directory made: %v", linked)
	file := filepath.Join(root, name+"-file")
	require.NoError(t, os.WriteFile(file, []byte("planted"), 0o600))
	own, _, err := videoJobsDir(b.install)
	require.NoError(t, err)
	stamp(own)
	for _, p := range []string{earlier, legacy, young, busy, otherInstall} {
		require.NoError(t, os.Chmod(p, 0o700))
	}

	b.sweepStaleVideoJobs()

	assert.True(t, gone(earlierJob), "an earlier process's stale job goes")
	assert.True(t, gone(earlier), "and its jobs' directory, emptied and stale")
	assert.True(t, gone(legacyJob), "so does the fixed name's of an earlier install")
	assert.True(t, gone(legacy))
	assert.DirExists(t, own, "this process's own stays, however empty and old")
	assert.DirExists(t, young, "a young one stays: another process of the install may use it")
	assert.FileExists(t, busyJob, "a young job's directory stays")
	assert.DirExists(t, busy, "and the one it is in")
	assert.FileExists(t, otherJob, "another install's are not looked at")
	assert.FileExists(t, targetJob, "a link is never followed")
	assert.FileExists(t, file, "a file of such a name stays")
	refused := 1 // the file
	if linked {
		refused = 2
		assert.True(t, !gone(filepath.Join(root, name+"-link")), "nor removed")
	}
	all := logged.String() + errs.String()
	assert.Equal(t, 1, strings.Count(all, "video sweep:"), "one line")
	assert.Contains(t, logged.String(), fmt.Sprintf("video sweep: 2 stale video job directories removed, 0 could not be; 2 earlier video jobs' directories removed, 0 could not be; %d names not the bot's own, not swept; 0 of the bot's own changed as they were opened, not swept", refused))
	assert.Empty(t, errs.String(), "nothing failed: no error")
	assert.NotContains(t, all, "tgbot-", "counts only, never a name")
	assert.NotContains(t, all, "video-job-")

	logged.Reset()
	errs.Reset()
	require.NoError(t, os.Remove(file))
	if linked {
		require.NoError(t, os.Remove(filepath.Join(root, name+"-link")))
	}
	b.sweepStaleVideoJobs()
	assert.Empty(t, logged.String()+errs.String(), "nothing left to sweep: nothing logged")
}

// D1 round 2, R2-1 (the scoped review's SP1, ruling 2): an earlier
// process's jobs' directory, empty, is judged by videoJobYoung as the job
// entries are: stamped 10 days ahead of the clock it goes, 10 minutes ahead
// it stays.
func TestSweepStaleVideoJobs_JudgesAnEarlierJobsDirectoryStampedAheadAsItsJobs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	root := videoTempRoot
	_ = captureInfo(t)
	_ = captureErrors(t)
	asIfANewProcess(t)
	name := jobsDirName(b.install)
	now := time.Now()
	far := filepath.Join(root, name+"-far")
	soon := filepath.Join(root, name+"-soon")
	for p, at := range map[string]time.Time{far: now.Add(240 * time.Hour), soon: now.Add(10 * time.Minute)} {
		require.NoError(t, os.Mkdir(p, 0o700))
		require.NoError(t, os.Chmod(p, 0o700))
		require.NoError(t, os.Chtimes(p, at, at))
	}

	b.sweepStaleVideoJobs()

	assert.True(t, gone(far), "an empty earlier jobs' directory stamped 10 days ahead goes")
	assert.DirExists(t, soon, "one stamped 10 minutes ahead stays")
}

// D1 round 2, R2-1 (the scoped review's SP2, ruling 3): the record's mutex
// is held across the check and the making again, so jobs of one process
// that find the parent gone at once make one new parent, not one each.
func TestVideoJobsDir_JobsOfOneProcessMakeOneParentAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	root := useVideoTempRoot(t)
	asIfANewProcess(t)
	const install = "0123456789abcdef"
	for round := range 5 {
		first, _, err := videoJobsDir(install)
		require.NoError(t, err)
		require.NoError(t, os.Remove(first))
		const n = 32
		var wg sync.WaitGroup
		start := make(chan struct{})
		got := make([]string, n)
		errs := make([]error, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				got[i], _, errs[i] = videoJobsDir(install)
			}()
		}
		close(start)
		wg.Wait()
		for i := range n {
			require.NoError(t, errs[i])
			assert.Equal(t, got[0], got[i], "round %d: every job of the process the same parent", round)
		}
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		require.Len(t, entries, 1, "round %d: one parent made again, not one a job", round)
	}
}

// D1 round 2, R2-1 (the scoped review's SP3, ruling 5): the jobs' directory
// swapped for a plain directory after the job opened it and before it
// makes its own in it (the name's seam runs there). The job's directory is
// made and opened through the parent's Root, in the directory opened;
// nothing is made at the path; the write lands there too, and the
// post-write check refuses the path. On Windows the jobs' directory, held
// by os.OpenRoot, cannot be renamed (os.OpenRoot shares no delete), so the
// swap itself is refused there and the test skips, saying so: that refusal
// is no test of the Root (the scoped review's F5).
func TestNewVideoJobDir_AParentSwappedAfterItsOpenGetsNothingByPath(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	useVideoTempRoot(t)
	asIfANewProcess(t)
	const install = "0123456789abcdef"
	parent, _, err := videoJobsDir(install)
	require.NoError(t, err)
	moved := parent + "-moved"
	prev := newVideoJobDirName
	t.Cleanup(func() { newVideoJobDirName = prev })
	var swapErr error
	newVideoJobDirName = func() string {
		newVideoJobDirName = prev // once
		if swapErr = os.Rename(parent, moved); swapErr == nil {
			swapErr = os.Mkdir(parent, 0o700) // a plain directory in its place
		}
		return prev()
	}

	dir, err := newVideoJobDir(install)
	if swapErr != nil && onWindows() {
		t.Logf("Windows: the jobs' directory held open as a Root could not be renamed: %v", swapErr)
		if dir != nil {
			_ = dir.remove()
			dir.close()
		}
		t.Skip("the swap itself is refused on Windows (os.OpenRoot shares no delete): no test of the Root here")
	}
	require.NoError(t, swapErr)
	require.NoError(t, err, "the job's directory is made and opened through the parent's Root")
	t.Cleanup(func() { _ = dir.remove(); dir.close() })
	madeIn, err := os.ReadDir(moved)
	require.NoError(t, err)
	assert.Len(t, madeIn, 1, "made in the directory opened")
	atPath, err := os.ReadDir(parent)
	require.NoError(t, err)
	assert.Empty(t, atPath, "nothing made at the path")

	_, err = dir.write([]byte("the sender's bytes"))
	assert.ErrorContains(t, err, "its path no longer names the file written")
	data, err := os.ReadFile(filepath.Join(moved, dir.name, videoDownloadName))
	require.NoError(t, err)
	assert.Equal(t, "the sender's bytes", string(data), "the write lands in the directory opened")
	atPath, err = os.ReadDir(parent)
	require.NoError(t, err)
	assert.Empty(t, atPath, "nothing written at the path")
}

// D1 round 2, R2-1 and R2-5 (the scoped review's SP6, the blind review's
// ZZ5): names planted in the temp directory cost the sweep no line each,
// no entry kept each, and hide no stale parent of the install's: 3000
// files of the install's prefix, then an earlier process's stale parent
// named to sort last. The names are read a batch at a time, and each batch
// looked at before the next is read (videoJobsNames' seam: before each
// batch, every planted name of the batches before is counted); only the
// bot's own directory is kept. The sweep takes the stale parent, in one
// line, as information, the planted names counted; a sweep that meets
// only those logs them as information again.
func TestSweepStaleVideoJobs_PlantedNamesHideNoStaleParent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	root := videoTempRoot
	logged := captureInfo(t)
	errs := captureErrors(t)
	asIfANewProcess(t)
	name := jobsDirName(b.install)
	const planted = 3000
	for i := range planted {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("%s-%04d", name, i)), nil, 0o600))
	}
	earlier := filepath.Join(root, name+"-zzzz")
	job := staleDir(t, filepath.Join(earlier, "video-job-z"))
	old := time.Now().Add(-2 * staleVideoJobAge)
	require.NoError(t, os.Chmod(earlier, 0o700))
	require.NoError(t, os.Chtimes(earlier, old, old))

	var s videoJobsSweep
	read, batches := 0, 0 // planted names read so far; batches read
	prev := videoJobsNames
	t.Cleanup(func() { videoJobsNames = prev })
	videoJobsNames = func(f *os.File) ([]string, error) {
		assert.Equal(t, read, s.planted, "batch %d: every planted name read before is looked at before it is read", batches)
		batch, err := prev(f)
		batches++
		for _, n := range batch {
			if strings.HasPrefix(n, name+"-") && n != filepath.Base(earlier) {
				read++
			}
		}
		return batch, err
	}
	found, err := s.candidates(root, b.install)
	require.NoError(t, err)
	assert.Greater(t, batches, planted/videoJobsBatch, "read a batch at a time")
	assert.Equal(t, planted, s.planted, "every planted name counted")
	require.Len(t, found, 1, "only the bot's own directory kept")
	assert.Equal(t, earlier, found[0].path)
	videoJobsNames = prev

	b.sweepStaleVideoJobs()

	assert.True(t, gone(job), "the stale job goes")
	assert.True(t, gone(earlier), "and its emptied, stale parent")
	all := logged.String() + errs.String()
	assert.Equal(t, 1, strings.Count(all, "video sweep:"), "one line")
	assert.Contains(t, logged.String(), fmt.Sprintf("video sweep: 1 stale video job directories removed, 0 could not be; 1 earlier video jobs' directories removed, 0 could not be; %d names not the bot's own, not swept; 0 of the bot's own changed as they were opened, not swept", planted))
	assert.Empty(t, errs.String(), "names not the bot's own are no error")
	assert.NotContains(t, all, "tgbot-")

	logged.Reset()
	b.sweepStaleVideoJobs()
	assert.Contains(t, logged.String(), fmt.Sprintf("video sweep: 0 stale video job directories removed, 0 could not be; 0 earlier video jobs' directories removed, 0 could not be; %d names not the bot's own, not swept; 0 of the bot's own changed as they were opened, not swept", planted),
		"a sweep that met only names not the bot's own")
	assert.Empty(t, errs.String(), "logs them as information")
}
