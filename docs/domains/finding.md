# Finding

Every read of titles for a viewer: Films, Shows, details, search, filters and lists; and a title's public artwork for anyone with its link.

## Words

- **Home:** the short first screen, the same on every device.
- **My list:** titles a viewer saved.
- **Mood:** a name for a saved filter: genres, how long, how old, a time to finish by.
- **Collection:** a set of titles of one kind: a franchise in watch order, a list someone made, a saved rule.
- **Filter:** a fact a viewer narrows a list by, such as unwatched, language, 4K or HDR.
- **Public artwork:** a poster, backdrop or photo of a person, kept as a picture beside the films or fetched for the operator. Never a picture taken from a film or out of its file.

## Must not

Read a title without a viewer, except its public artwork (per-viewer access filtering is not built yet; see rules 1–2); write a title; rank by other people's viewing.

## Rules

1. **Viewer-access filtering (not built yet).** The planned invariant is that no title is read for a viewer except through that viewer's access (lists, counts, positions, search, suggestions, Continue watching and next episode). Today, Finding does not filter by viewer access and every account sees the whole listed collection; any future access filtering work is a separate issue.
   - `List(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, kind Kind, query Query) (Page, error)`, `Letters(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, kind Kind, order string, filters Filters) ([]Letter, error)`, `ListFacets(ctx context.Context, pool *pgxpool.Pool, _ Viewer, kind Kind) (Facets, error)`, `Title(ctx context.Context, pool *pgxpool.Pool, _ Viewer, id string) (Details, error)`, and `Search(ctx context.Context, pool *pgxpool.Pool, _ Viewer, query, from string, limit int) (FoundPage, error)` in `internal/finding` accept a `Viewer` parameter and currently ignore it for access filtering.
   - `ContinueWatching(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, from string, limit int) (ContinuingPage, error)` in `internal/finding` uses `viewer.ProfileID` when calling `place.ContinueWatching` to read that profile's history, and ignores `viewer` (`AccountID` / viewer access) for access filtering.
2. **Hiding restricted titles (not built yet).** The planned invariant is that a viewer is never shown that something they may not see exists, counts included. Because per-viewer access filtering is not built yet (rule 1), no title is hidden by viewer access today; any future work to enforce this is a separate issue.
3. Nothing is ranked or hidden by what other people watch. A suggestion comes from the titles themselves and from the viewer, and shows its reason.
4. Films and Shows hold everything the viewer may see, however the operator keeps the files.
5. Lists filter and sort on stored facts. An answer is shaped at the edge.
6. A cursor carries only the values its sort orders by. A name or year cursor also carries the sort rule it was made under, and one made under another rule is refused as `list-changed` with `reload`. A filtered list cursor also carries its filter fingerprint inside its sort field (omitted when unfiltered), and one made for different filters (including filtered vs unfiltered) is refused as `invalid-request`.
7. Public artwork is served to anyone with its link, without a viewer. Its link names the title, the kind of picture where it is not the poster, and a digest of the picture's version, and nothing else: not where the picture is kept, its file's name or anything else of the title. Every link that names no listed title's current picture is refused alike, so no answer shows that a title exists. Nothing else of a title is read without a viewer.
8. Search reads only what is stored: a title's name, compared as the catalogue compares names, and the director and cast its enrichment stored. It never asks a provider, so with metadata lookups off, or for a title with no stored facts, a title is found by its name alone and no person finds it. The folding runs in the database with its `pg_unicode_fast` collation, so it needs PostgreSQL 18 or later and a UTF8 database; on any other a search is refused as `failed` and nothing else is affected. A search cursor belongs to its query: another query's is refused as `invalid-request`.
9. **Derived subtitle tracks (not served yet).** A derived track is text read from a PGS picture subtitle whose declared language, taken as its base language (the code before any script or region subtag, so por-BR is por), is one of eng, spa, deu, fra, swe, fin, dan, nor, nld, ita or por; nob and nno count as nor. A missing language is never guessed. It names its source in `derivedFrom`, absent on every other track, and its text is machine-read and may contain errors. It is an addition: the picture subtitle stays listed and selectable as itself. No default and no language hint picks a derived track.
10. **Personal collections.** A personal collection belongs to one profile and stores ordered membership of films and shows without modifying original media or library tables. Every read and write resolves the signed-in device's current acting profile through People; a malformed, unknown, or another profile's collection id answers `collection-not-found` (404) alike, and ownership is checked before any title lookup so existence never leaks. Names are cleaned and trimmed without truncation (1 to 128 Unicode code points); each profile keeps at most 50 collections and each collection at most 500 saved rows. Adding an already-present title (or a merged alias) is idempotent and preserves its position; reading omits hidden or removed titles (and excludes them from `itemCount`) and resolves merged titles, deduplicating at the earliest position; reordering accepts the exact set of currently listed canonical titles (answering `collection-changed` with `409` and `reload` when a well-formed list no longer matches) and preserves hidden or removed rows behind them. Deleting a profile during `people.Purge` cascades to its collections. Public and shared collections are not offered.
