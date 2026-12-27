# Domains

The parts of jellyscale, what each one owns, and the rules a change must keep. Reviewers check changes against this file and the domain files under `docs/domains/`.

- These rules describe what must hold across the server.
- A change that needs a rule to bend updates the rule in the same change and explains why.
- Technical invariants of the video engine live in [docs/engine/](docs/engine/README.md).

## The domains

Seven domains and one edge. A domain owns its data: only its package writes it. A task names its domains and its agents read only those files, plus Platform.

| Domain | Responsible for | Words | Must not |
|---|---|---|---|
| [Collection](docs/domains/collection.md) | What exists: finding files, naming, reading what a file holds, keeping identity | title, version, track, cut, place films are kept | Serve requests; decide access; know a viewer |
| [Finding](docs/domains/finding.md) | Every read of titles for a viewer: Films, Shows, details, search, filters, lists; and a title's public artwork, such as its poster, for anyone with its link | home, my list, collection, filter, poster | Read a title without a viewer, except its public artwork (per-viewer access filtering is not built yet: `finding` signatures that take `Viewer` currently ignore it for access; future access work is a separate issue); write a title; rank by other people's viewing |
| [Playback](docs/domains/playback.md) | One viewing from Play to stop: the decision, the plan, the link, steps, track switches, refusals, limits, moves | playback, plan, step, media link, reason | Run media tools; write history rules |
| [Making](docs/domains/making.md) | Everything made from a film: segments, extracted tracks, fonts, pictures; jobs, workers, capacity, the storage budget | made version, job, spec, segment, budget, machine | Know HTTP, accounts or access; refuse a viewer (it reports capacity, Playback refuses) |
| [Place](docs/domains/place.md) | One history per person and title; what "played", "continue" and "next episode" mean | place, played, continue watching, next episode | Know devices, playbacks or HTTP; show one person another's history |
| [People](docs/domains/people.md) | Who someone is, and what they may see and when | account, profile, device, invitation, circle, limits | Query titles; put a credential in a link, or where page scripts can read it |
| [Together](docs/domains/together.md) | Groups in step; moving a film between devices | group | Give a member anything Playback would refuse them alone |
| [Contract](docs/domains/contract.md) (the edge) | HTTP, the published contract, the one writer of refusals | capability, reason, action | Hold domain logic or SQL |

[Platform](docs/domains/platform.md) is not a domain: the database, the stores, metrics, configuration and roles, with the rules every domain keeps.

## How domains talk

- Inside a process, plain calls in one direction: Contract → Finding, Playback, Place, People, Together → Collection's types. As a scoped exception for operator-only match inspection, Contract calls Collection's `MatchService` to read a title's stored match and file clues, fetch read-only metadata provider suggestions, and proxy signed suggestion posters; Collection still knows no viewer or HTTP serving.
- Playback calls Making (ensure a job, read capacity), Place (report a position) and People (`DeviceSignedIn`: whether the device a media link belongs to is still signed in; `DeviceProfileIn`: which profile the device currently acts as, so a report under another profile moves no place or watched state; `ProfileRemovedIn`: whether a profile was removed, the one case in which a report under another profile still moves the place of the profile its playback started under; `AccountDevicesIn`: the devices an account has signed in, so the account limit counts the playbacks of all of them).
- The operator's purge of a removed person (`people.Purge`) is handed Playback's `ForgetPersonIn`, which deletes the person's playbacks and calls Place (`ForgetIn`) and Making (`ForgetPersonIn`) in the same transaction. People never calls Playback.
- Place calls Collection for the IDs a title answers to after joins, and, for a set of IDs in one call, each one's kept title, whether it is listed, an episode's show, season and order, and the next listed regular episode with when it was first listed; it reads no Collection table itself.
- Finding (`ContinueWatching`) calls Place (`place.ContinueWatching`) for a viewer's Continue watching, passing only `viewer.ProfileID`. Passing viewer access so a page is filtered before it is cut is not built yet; any future access work is a separate issue.
- Finding's personal collections call People (`ActingProfile`, `LockActingProfile`, `CleanName`) so every read and write acts for the device's current acting profile (never a profile id from a request) and refuses a signed-out device; `people.Purge` removes a profile's collections via foreign-key cascade.
- Between processes, only through Postgres and the stores. No process calls another, and there is no event bus.

## Words

A viewer is never shown a domain word that needs explaining: a plan is shown as "how this plays and why".

- **Title:** a film, show, season or episode a person recognises.
- **Version:** one content and description of a title; its files that agree on both are copies of it.
- **Track:** an audio or subtitle track of one version.
- **Playback:** one viewing on one device, from Play to stop.
- **Plan:** the stored decision of how a title plays, why, and what is offered.
- **Profile:** a person, the holder of a history.
- **Place:** where a person stopped in a title.
- **Reason:** plain words for a refusal or a conversion, from one list.
