# rekordbox Compatibility Checklist

Fill this in by hand on a Mac with the virtual drive attached. Mark each line PASS, FAIL or N/A and note the rekordbox version and library mode (Device Library or OneLibrary). Nothing here has been run yet. Unit tests do not count as evidence for any line.

Environment: rekordbox version ____  macOS version ____  Mac model ____  Date ____

## Device recognition
- [ ] Volume appears in Finder and in `diskutil list` as external, removable USB
- [ ] `system_profiler SPUSBDataType` shows the device under the USB bus
- [ ] rekordbox lists the drive under Devices in Export mode

## Export (Device Library)
- [ ] Export a single track
- [ ] Export a playlist
- [ ] Export playlist folders
- [ ] Cue points, hot cues, beat grids present after export
- [ ] Artwork and waveforms present after export
- [ ] Eject from rekordbox / Finder succeeds
- [ ] Re-attach; library still intact and visible in rekordbox
- [ ] Incremental export (add tracks) updates the existing export
- [ ] Delete tracks and playlists; the export reflects it

## Export (OneLibrary)
Repeat every item in the previous section in OneLibrary mode.

## Hardware
- [ ] Copy the finished export to a real USB stick
- [ ] Stick loads on DJ hardware (model ____): tracks, cues, grids, waveforms, artwork

## Integrity (run on the server after the session)
- [ ] `fsck.vfat -n` on the image reports no errors
- [ ] Image SHA-256 before/after a no-op re-attach is unchanged

## Notes / failures
