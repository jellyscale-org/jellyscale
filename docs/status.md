# Status

jellyscale is being rebuilt: a new plan and new server code, with only the video engine brought over (D-20261128-start-net-new).

| | State |
|---|---|
| The new server | Being built: see below. The plan is in `tasks/`, in `tasks/order.txt` order |
| The video engine | In the tree, with its tests. It still carries some of the earlier server's shapes; the new worker scans and reads films, but playback jobs are not wired ([engine/gaps.md](engine/gaps.md)) |
| The earlier server | Removed from the tree (D-20261128-remove-old-server). The tag `pre-rebuild` keeps it, with its documents, and builds it. `main` builds the new API and worker roles, but no playback is served |
| Octave | Asked to pause building against the earlier contract until a new one is published |
| The owner's test installation | Runs the `pre-rebuild` build until the new server can replace it |

## What is built

This section lists each capability of the new server as it lands, in the words of PRODUCT.md.

- **Sign in and watch — the API and the `api` start (JS-301):** an app can learn that jellyscale runs at an address, which versions it serves and what each version offers, without signing in; a developer can read the published contract from the running server. An operator starts the `api` role with one configuration file, and replicas agree on a database before any of them answers.
- **Sign in and watch — where films are kept:** an operator declares each place films are kept, and the place for what the server makes, on a local disk or in object storage, each with its own credentials from the environment, and `jellyscale location check` says before rollout what would be refused and which places answer. No role writes a place yet.

### Collection

- **Sign in and watch — the films and shows in each place:** when the worker role starts, and when the operator asks (`jellyscale scan request`), each film and episode in a declared place becomes a title, named from its files as a person reads it, with its versions and without its extras, and keeps its identity when it is moved or renamed; `jellyscale scan report` says what was found, hidden, held and not sure of ([operating/collection.md](operating/collection.md)). Playing them is not built.
- **Sign in and watch — what a video file holds:** after a scan, workers read each video's length, real picture, audio and subtitle tracks, chapters, keyframes and video end in the background. MP4 chapter names are parsed within their own read bounds, and chapter tracks are not offered as subtitles. Disc images and folders are reported as a kind that cannot be read yet. A film is read whole or not at all; failed reads are reported with their reason and tried again where that can help, and an upgrade has every film already listed read. A file seen with another version is checked by its content and description before anything read from it is used again; a check that finds a film replaced or gone, or a file beside one gone, queues a scan, which confirms nothing gone. A read stopped by one of the server's own limits says which, and never calls the film damaged. Subtitle and sound files beside a film are listed and read, each on its own, with their language and marks; sound files beside a film can't be played yet.
- **What each film holds is known (JS-304):** the server reads each film once, wherever it is kept, and knows its picture (including HDR and Dolby Vision), every audio and subtitle track, its chapters, its cuts and keyframes, the fonts and the files beside it; a renamed film, disc folder or `.iso` keeps its title and history; a damaged or half-copied file is judged by the media tool and told plainly, and a film that passes one of the reader's own limits is told as that limit and not read again without end; checks never wait behind rereads, and an idle reader asks one cheap question however large the library; fonts no copy still names are removed, and nothing a viewer needs is. Not yet: playing it, or showing any of it to a viewer.

### People

- **Sign in on a phone (JS-305):** the API for a phone app to sign a person in on the operator's identity provider and stay signed in, sign-out, operators chosen by the provider, removals at the provider noticed within an hour, and the operator's account commands ([operating/sign-in.md](operating/sign-in.md)). Exercised against PocketID 2.19.3 by the integration tests, once with a passkey from Chromium's virtual authenticator, and once from an Android emulator's browser with a login code; not by Octave's apps, which don't use it yet, and with no passkey on a real phone.
- **See and sign out each device (JS-339):** a person lists every device signed in as them, with its app and name, when it signed in and was last used, and which one they are using, and signs out any one; an operator lists an account's devices and signs out one or all from the deployment, with the provider down. Exercised against PocketID 2.19.3 and a stand-in provider by the integration tests; not by Octave's apps. No playback exists yet.
- **Dependable sign-in (JS-340):** who is an operator follows the newest answer from the provider and is shown as unconfirmed while it can't be confirmed; delayed account checks are reported; the api role bounds slow requests, connections and what people who aren't signed in can make it ask of the provider, and says when a bound is reached; the provider is reached over HTTPS; account commands take an ID in any case, and names can't disturb the operator's lists ([operating/sign-in.md](operating/sign-in.md)). Exercised by the integration tests, with PocketID 2.19.3 and a stand-in provider; not by Octave's apps, on a weak real connection or under a real flood. Heavy traffic from people who aren't signed in may still delay or stop new sign-ins.

- **A server to build a client against (JS-307):** from a checkout, one command runs a disposable jellyscale on the developer's own machine, with PocketID, an operator, a viewer and one person not let in, and invented films and shows ([client-development.md](client-development.md)). Exercised on Linux with Chromium and its virtual passkey, and from an Android emulator's Chrome without an app; not by Octave's apps, on macOS or with a person's passkey.

## Merged, not yet tried on a real device

- **Films and Shows (JS-306, the lists):** the API for a signed-in app to list every film and show, by name, year or when added, in pages, and to learn where each first letter starts so it can jump there; a show is listed once and sorts by its newest episode; names are compared as people read them, and numbers in them by value. Titles have no posters yet. Exercised by the Go integration tests; not on a real device, by Octave's apps or on the test installation.
- **Title details (JS-364):** the API for a signed-in app to open any title: a film's or an episode's versions, each with every audio and subtitle track and its marks, and its chapters; a show's seasons and episodes; and why a version can't be used, without hiding the others. An episode its file does not name has no name. Exercised by the Go integration tests with synthetic films; not on a real device, by Octave's apps or on the test installation.
- **Sign in on the web (JS-310):** the API for Octave Web to sign a person in at the server's address through the identity provider using a single-use fragment code finished by a same-origin `POST`, an HttpOnly `SameSite=Strict` session cookie paired with a per-origin page key header, fresh proof (`prompt=login`, `max_age=0` and `auth_time`), origin checks, `no-store` and `Vary` headers, fixed 14-day idle and 30-day longest limits, sign-out cookie expiry and device-list integration ([operating/sign-in.md](operating/sign-in.md)). Exercised by the Go integration tests, and in Playwright's Chromium and Firefox, at desktop and phone sizes, against PocketID 2.19.3 with virtual passkeys. Not on a real device, by Octave Web or on the test installation, and a real back/forward-cache restore is unchecked.

## What is in the tree

The video engine ([engine/README.md](engine/README.md)), its tests and the scripts that run them. Of the earlier server only what the engine's tests read is left: some recorded observations in `compat/`. Some behaviour was proven only through the earlier server; [engine/gaps.md](engine/gaps.md) lists it with the task that has to prove it again. No server image is built or published.

## What runs on a change

A code change runs the video engine's tests against real Postgres, both kinds of S3 storage and real ffmpeg: `lint-and-unit`, `integration` and `browser`, which drives Chromium and Firefox through the identity provider's passkey step ([testing.md](testing.md)). The earlier server's gates (routes, sign-in, web client, roles) are retired.
