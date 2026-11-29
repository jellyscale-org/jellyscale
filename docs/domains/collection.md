# Collection

What exists: finding files, naming them, reading what a file holds, and keeping identity.

## Words

- **Title:** a film, show, season or episode a person recognises.
- **Version:** one distinct content of a film or episode. Files with the same content are copies of one version.
- **Track:** an audio or subtitle track of one version.
- **Cut:** a different edit of a film. It is another title, linked to its film.
- **Place films are kept:** a location the operator declares, on local disk or in object storage. Viewers never browse one.

- **Present, held, hidden:** what a file's record is. **Held:** missing, but still listed and refused at Play, because it can't be believed gone: its location lost more than half of its films, or it can't be recognised elsewhere. **Hidden:** not listed.
- **Covered:** a missing file whose bytes a listed file holds. It is hidden, never held.
- **May only be away:** a location that doesn't answer, answers empty, or has lost more than half of its files, copies elsewhere or not. While a title's file may still be there (in such a location, held, or not readable), the title is neither renamed nor joined; it plays through a copy under its old name.
- **A hidden title** has no present or held file. It is in no list, and comes back with its history when a file of it is found again. After 30 days it counts as **removed**: only what the server made from it may then be cleared. No title and no file record is ever deleted.
- **Join:** two films, or two shows, that turn out to be one become one under the older, and the newer's ID resolves to it. Renaming back does not undo it. Episodes never join: two listed with the same numbers are reported.

## Must not

Serve requests; decide access; know a viewer.

## Rules

1. A title's identity survives a rename, a rescan and its file being absent for a while. Its history and everything made from it stay with it.
2. Several files of one film are one title. Joining two titles leaves the older identity, and the other still resolves to it.
3. A track's identity names one track of one revision of a file, or nothing. After a file is replaced, an old identity is refused with a reason; it never silently names another track.
4. A viewer's pick of a track is stored as a description (kind, language, forced, for the deaf, commentary), so it follows them to the next episode and to another version.
5. A place that can't be reached is never taken for an empty one: no title is removed because storage was missing.
6. What the collection knows about a file comes from the file and the files beside it, which always win. TMDB fills what they lack only when the operator turns it on (D-20261128-outside-metadata).
7. Collection records facts about a title. It records nothing about who may see it beyond the marks People reads.
