# Collection

What exists: finding files, naming them, reading what a file holds, and keeping identity.

## Words

- **Title:** a film, show, season or episode a person recognises.
- **Copy:** one stored file of a film or episode.
- **Version:** what was read of a film or episode: one content with one description (its tracks, chapters and the rest the file says of itself). Copies that agree on both are copies of one version. Copies with the same content whose descriptions differ are separate versions of one title, with one history. A copy whose description can't be compared is a version of its own for each version token.
- **Unchecked:** a copy that is new, or whose file has been seen with another version token, and has not since been matched to a version. It adds no version.
- **Track:** an audio or subtitle track of one version.
- **Cut:** a different edit of a film. It is another title, linked to its film.
- **Place films are kept:** a location the operator declares, on local disk or in object storage. Viewers never browse one.

- **Present, held, hidden:** what a file's record is. **Held:** missing, but still listed and refused at Play, because it can't be believed gone: its location lost more than half of its films, or it can't be recognised elsewhere. A missing path that now lists another file is hidden, not held. **Hidden:** not listed.
- **Covered:** a missing file whose bytes a listed file holds. It is hidden, never held.
- **May only be away:** a location that doesn't answer, answers empty, or has lost more than half of its files, copies elsewhere or not. While a title's file may still be there (in such a location, held, or not readable), the title is neither renamed nor joined; it plays through a copy under its old name.
- **A hidden title** has no present or held file. It is in no list, and comes back with its history when a file of it is found again. After 30 days it counts as **removed**: only what the server made from it may then be cleared. No title and no file record is ever deleted.
- **Join:** two films with the same identifier or kept together in the film's own folder, or two shows that turn out to be one, become one under the older, and the newer's ID resolves to it. Renaming back does not undo it. Name and year alone never combine two present films: both stay listed and are reported. Episodes never join: two listed with the same numbers are reported.

## Must not

Serve requests; decide access; know a viewer.

## Rules

1. A title's identity survives a rename, a rescan and its file being absent for a while. Its history and everything made from it stay with it.
2. Several files of one film that share an identifier, share the film's content, or are kept together in the film's own folder (any ancestor folder below the location root named with the film's name and year) are one title. Name and year alone never combine two present films; a replacement matches by name and year only when no other non-hidden title has that name and year and every file of it is confirmed gone (including a lone replacement first listed after a held or awaited title lost its last present file, once the loss is confirmed and provided no other namesake was listed before the loss began — ignoring only ones already hidden before the loss began — whatever its state now). Joining two titles leaves the older identity, and the other still resolves to it. Giving distinct versions of one combined film different identifiers separates them under the older identity; identical copies and titles waiting on a file stay together and are reported.
3. A track's identity names one track of one version, or nothing. After a file is replaced or its description changes, an old identity is refused with a reason; it never silently names another track.
4. A viewer's pick of a track is stored as a description (kind, language, forced, for the deaf, commentary), so it follows them to the next episode and to another version.
5. A place that can't be reached is never taken for an empty one: no title is removed because storage was missing.
6. What the collection knows about a file comes from the file and the files beside it, which always win. TMDB fills what they lack only when the operator turns it on.
7. Collection records facts about a title. It records nothing about who may see it beyond the marks People reads.
8. Nothing read earlier from a file is used for an unchecked copy: not its facts, its track identities or its seek data. Its title stays listed with its history, and a checked copy of it still plays.
9. Old rows' sort facts are filled before the `api` role reports ready. A change of the sort rules ships a migration that empties `sort_name` and `sort_group`, raises `minimum_revision`, and raises the sort rule that cursors carry.
10. A change of a reading's stored shape ships a migration that converts the stored rows in place. Where only the code that reads files can convert them, the migration marks the rows and each role converts them before it reports ready. It re-queues them only when the new shape needs facts not yet stored, and either way every track keeps its identity.
11. A change to what reading a film yields (a fact, its value or which copies it covers) raises `readerVersion` in the same change, so every film read before it is read again. When the change reaches only some readings, its migration records the others as read by the new version, so only these are read again. A stored reading is never corrected by resetting a database or by a rescan the operator must start, because viewers' places and history depend on the titles it holds.
12. An episode was first listed when its earliest file was first found (media_sources.added_at, hidden files included). File rows are never deleted and their added_at never changes.
13. Which sound track is a film's original comes first from what the film's own Matroska file marks, original or dub: never from a track's default flag, place, title or language. Once the file marks one sound track original, the file's other sound tracks are not; a dub mark says only that its own track is not. When the file marks no sound track original, an unmarked single-language audio track inside the film (excluding commentary and audio-description tracks) falls back to TMDB's cached original language (with source `provider`), matching base languages so `nor`, `nob` and `nno` match each other and `zho` and `cmn` match each other; missing enrichment, ambiguous provider values (`xx`, `cn`, `sh`, `hbs`, `mul`, `mis`, `zxx`), untagged or non-single-language tracks, commentary and audio-description tracks under provider fallback, sound files beside the film and subtitle tracks say nothing. A file's own mark always wins, even when it disagrees with the provider. A Matroska track that names no language keeps the English ffprobe reports for it.
14. A film's peak bitrate is read from the file with the rest of what a read yields, and stored on its reading. One not known is NULL and never a light film. A Matroska film's bound from its Cues is never stored over an exact peak. Play-asked packet counts are always claimed first (preferring a disk copy when both disk and object storage exist). When no Play-asked count is waiting, a worker automatically counts read Matroska films that still hold a bound and have a copy on a local disk location (scanning only that disk copy, never object storage, and backfilling already-read disk films and object-storage-to-disk moves); object storage stays on demand and is queued only for a film a Play needs it for. Either way, counting is the worker's job in the background, never a request's.
15. A derived track, the text read from a PGS picture subtitle (rule 9 of [finding.md](finding.md)), has its source track's identity with `.ocr` after it. The identity is worked out when asked and never stored, so it is refused whenever its source's is. Only a PGS track of the film's own file in a language that has a data pack has one; the identity made for any other track names nothing. The derived track keeps its source's language and forced mark and is never the default.
