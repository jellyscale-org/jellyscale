# Films and shows

For the operator: how files become films and shows, what a scan does, and what you can't undo.

## Scanning

The `worker` role finds your films. A scan runs when a worker starts, and when you ask. Both commands read the configuration file and the database password, as the roles do:

```
jellyscale worker --config <file>
jellyscale scan request --config <file> [--gone <location>]...
jellyscale scan report --config <file>
```

The report shows the latest scan: what it hid, held, left out, couldn't read and wasn't sure of, each by file.

Every worker must declare the same films locations. While running workers differ, as during a rollout that changes them, scans wait and nothing is hidden. Moving the made location means stopping every worker.

## Reading files

A scan lists a film before it is read. Workers read each video's picture, sound, subtitle tracks and chapters in the background; there is no switch to turn reading on. After an upgrade, the films already listed are read without a scan having to find them again. The report says how many wait, what could not be read and why.

A film is read whole or not at all.

**A changed file is checked before anything read from it is used again.** A file counts as changed when its size or modification time differs on disk, or its ETag differs on object storage. Until the check succeeds, nothing read earlier is used for that copy, and a film with no other ready copy isn't ready. The check reads samples of the content and the file's description, not the whole film. The same content and description keep what was read, also after a rename or a move between disk and object storage. Copies of one film whose descriptions differ are separate versions of one title, with one history; the report names them. Some files can't be checked this way, such as containers other than Matroska and MP4; each is read in full again for every new version, and the report names it. **A file replaced with other content waits for a scan,** which the check queues by itself.

## Scans nobody asked for

A check queues a scan when only a scan can settle what it found: a film replaced with other content, or a subtitle or sound file beside a film that is no longer there (moved, removed, or either half of an `.idx`/`.sub` pair). This can happen while a file is still being copied. The report says that the server queued the scan and why. Such a scan confirms nothing gone, and a scan you have waiting keeps your confirmations. One sighting queues one scan, however often the check is tried again; a file that changes again counts again. A store that refuses, times out or can't be reached queues nothing and is tried again.

## Files beside a film

A file in the video's folder, named as the video and then any dot-separated words, belongs to it:

- **Subtitles:** `.srt`, `.ass`, `.ssa`, `.vtt`, `.sup`, and `.idx` with its `.sub`. The name gives the language, `forced`, `default`, `sdh`, `cc` or `hi` (for the hard of hearing) and `commentary`; other words are the title. An `.idx` gives a track for each language it names. Only the first of them can be played for now.
- **Sound:** `.mka`, `.ac3`, `.eac3`, `.dts`, `.thd`, `.aac`, `.m4a`, `.flac`. What the file says of itself wins, and its name fills the rest. These are listed but can't be played yet.

At most 128 files are used for a video, and 32 languages of an `.idx`; the report says what is left out. A file added or changed is picked up by a scan. A changed one is checked without one. A file that is not what its name says is reported, and costs the film nothing.

**Every file is read for what it holds and nothing else.** A file that turns out to be a playlist or a manifest naming other files or addresses is not followed when it is read.

**Every version changing at once,** as after a restore or a re-upload, means no film is ready until it has been checked. How long that takes depends on your storage. A check reads about 70 KB of a Matroska file with little in it, as much as its fonts where it carries many, and for an MP4 its whole index (a few MB for a long film).

**Don't keep or restore a file's time after editing it.** On disk, an edit that leaves the size and the time as they were is not seen by anyone, and a viewer may then get the wrong track, subtitles or seek position with no warning. Tried: restoring the time with `touch -r` after `mkvpropedit` or `mp4track` hides the edit, and `exiftool -P` can where the old time had whole seconds; `cp -p`, `mv`, `rsync -a --checksum` and POSIX-format `tar` carry such a file over. Used as usual, none of those editors hides an edit. Not tried: graphical editors with a keep-the-date option, and disks or shares that keep coarse times. If you did this, update the file's time (`touch <file>`) and ask for a scan: the file is then checked and the edit found.

- **A file that is not a video, or has no picture,** is not read again until its content changes.
- **A store that refuses, times out or cuts a read** is never held against the film. That copy is tried again, and another copy of the film is read meanwhile.
- **A read that fails for no known reason, or passes the time or memory limit,** is tried again after a minute, then after twice as long each time, up to once a day. So is one whose worker died during it. A new version of the file is tried at once. A worker that stops cleanly gives its read back, to be taken at once.
- **Past any other limit** (tracks, chapters, tool output), the file waits for a version of jellyscale that raises the limit. This does not mean it is damaged. A keyframe index or subtitle positions past their limit are left out, and the rest of the film is read.

Nothing made from a film, such as chapter pictures, is removed because the film waits to be checked or read. While workers declare different films locations, nothing is read.

MP4 chapter names are read by jellyscale rather than by the media tool. They have their own bound: at most 2,000 entries and 16 MiB, with at most eight reads at once. A file past that bound is reported as passing jellyscale's limit, not as damaged, and is read again when the limit is raised.

## Naming films

| Name | Listed as |
|---|---|
| `Example Film (2001).mkv`, `Example.Film.2001.1080p.BluRay.mkv` | Example Film, 2001 |
| `Example Film (2001)/movie.mkv`, the folder's only video | Example Film, 2001 |
| `Example Film (2001) {tmdb-1234}.mkv`, `[imdbid-tt0000001]` | the identifier is used for matching |
| `Example Film (2001) - Director's Cut.mkv` | a cut of its own, linked to the film. Also Extended, Unrated, Uncut, Theatrical, Final Cut, Special Edition, Redux, `{edition-Name}` |
| `Example Film (2001) - Part 2.mkv`, `CD1` | one title for each part |
| `Example Film (2001).iso`, or a `BDMV` or `VIDEO_TS` folder | a film. It can't be played yet |

**Give every film a year.** Without one a film is listed by its name alone, and is never matched or joined by name.

Several files with the same name and year, or the same identifier, are one film with several versions.

A folder that has named a film, such as `movie.mkv` alone in it, goes on naming that file whatever you add beside it. Two cases read `movie` instead: a first scan that finds another video beside it, and renaming the folder while it holds a second video. A film renamed that way keeps its history. Name the file after the film to give it its name for good.

## Naming shows

Keep a show in a folder named after it, with its year, and a folder for each season: `Example Show (2009)/Season 01/Example Show - S01E02 - Title.mkv`. `1x02`, and in a season folder `02 - Title`, also work. A season folder may also be `S01`. Specials go in `Specials` or `Season 00`. A file of several episodes is named `S01E01-E02`; `S01E01-02`, `S01E01E02E03` and `1x01-1x02` also work. Two or more digits straight after a dash are a further episode, so put spaces around the dash before a title that starts with a number: `S01E02 - 24 Hours`.

A folder with a year and one without are two shows, even with one name. Add the year to join them.

## Trailers, extras and samples

They are left out when the name **ends** by saying what they are (trailer, sample, featurette, behind the scenes, deleted scenes, interview, with a number if you like):

- after a film's year: `Example Film (2001)-trailer.mkv`, `Example Film (2001) - Trailer 2.mkv`
- attached to an episode code by a dash or brackets, **with no space**: `Example Show S01E02-trailer.mkv`
- after the name of a video beside it: `Example Film-trailer.mkv` next to `Example Film.mkv`
- for a sample, after the words that follow a film's year: `Example.Film.2001.1080p.x264-GRP.sample.mkv`

or when they are in a folder named `Extras`, `Featurettes`, `Trailers`, `Samples`, `Sample`, `Behind the Scenes`, `Deleted Scenes` or `Interviews` inside a film's or a show's folder.

Words set apart after an episode code are the episode's title, whatever they say: `S01E02 - The Interview` is an episode, and a trailer named `S01E02 - Trailer` is listed as a version of episode 2. A video named any other way is listed.

## Posters

A film's poster is `<file name>.jpg`, `<file name>-poster.jpg`, or `poster.jpg` in a folder that holds only that film. A show's is `poster.jpg` in its folder. `jpeg`, `png` and `webp` work too. No picture is made from a film.

## Moving, renaming and replacing files

A file moved or renamed, between disk and object storage too, keeps its history when its content is unchanged. So does one copied first and removed later. A new location must be declared before the scan.

A re-encoded or replaced file is recognised only by its identifier, or its name **with a year**. Two nearly identical copies of one film may be taken for one file. When the server isn't sure, it lists the file as a new title and says so in the report.

## What you can't undo

**Joins are for good.** Two films, or two shows, that come to have the same name and year, or one identifier, become one. Renaming back does not separate them. Check the report: it names each join. Removing the cut or part word from a name joins that file into the film. When swapping or chaining the names of two films, finish before you ask for a scan, and don't start a worker meanwhile.

A film or show that could be joined with two that name different identifiers is joined with neither, and every report says so until you give its files the right identifier.

**Episodes are never joined.** If two files come to have the same season and episode numbers, both stay listed, each with its own history, and every report names them until one has its own number.

## Missing files

A missing film leaves every list at the scan that finds it gone, and comes back with its history if it returns.

A location that doesn't answer changes nothing. One that answers but lost more than half of its films, found nowhere else, hides none of them: they are **held**, listed but not playable. A mostly blank file is held too.

The report groups waiting files by what would end their wait. Files in a location that didn't answer wait for it to answer again, or for you to take it out of the configuration. Files in a folder that couldn't be read, or that couldn't be read themselves, wait for you to fix access. Files behind a skipped link wait for the files to be there without the link, or for you to take the location out of the configuration. Confirming files gone ends none of these waits.

For missing files that a scan looked for and didn't find, the report offers:

```
jellyscale scan request --config <file> --gone <location>
```

First fix anything the report says **could not be read**. A folder or file that couldn't be read in the same location may hold a missing file. An unread video in another location may be a missing file of the same size that moved. Until those are fixed, confirming files gone could hide the wrong title, and a film could then be joined with another for good.

A location you take out of the configuration is not held: its films are hidden unless a declared location has them. Copy them first.

**Nothing is renamed or joined while files may only be away.** That is so while a location doesn't answer, answers empty, or has lost more than half of its files, even when their copies are elsewhere: it may be a disk that isn't mounted. It is also so for a film with a held file, or one that couldn't be read. Each film keeps its old name and plays through its copy, and the report says what is waited for. The change goes through when the files are there again, when you take the location out of the configuration, or, for missing files the report offers it for, when you confirm with `--gone` after fixing anything it names. So if you move and rename most of a location's films elsewhere, run `--gone` once you are done and have fixed anything the report names.

For an unmounted volume to be noticed, point a disk location at a folder inside the volume, not at the mount point.
