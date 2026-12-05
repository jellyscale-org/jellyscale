# A jellyscale to build a client against

One command runs a jellyscale built from your checkout, on your own machine, with an identity provider, ready-made people and invented films and shows. It needs no account anywhere and nothing private. Everything in it is thrown away when you stop it.

It is for development only. It is not part of the server, and it is not how an operator installs jellyscale.

## What you need

- Linux. macOS may work and has not been tried.
- Git, and [Go](https://go.dev/dl/) (it fetches the version `go.mod` names by itself).
- Docker, running.
- `ffmpeg` and `ffprobe` 6.1 or later on `PATH`, with libx264, libx265 and libsvtav1.
- Ports 8420 and 1411 free, and about 500 MB of disk for the films and the server while it runs.

The first run downloads Go modules and two container images (Postgres and [PocketID](https://pocket-id.org)).

## Start and stop

```sh
git clone https://github.com/jellyscale-org/jellyscale
cd jellyscale
go run ./tools/devserver
```

It is ready when it prints `jellyscale is ready.`, under a minute once the downloads are there. The films are read in the next few seconds. **Ctrl-C** stops it and removes its containers and files.

For another build, check out any commit of `main` that has this page, then run the same command.

| | Address |
|---|---|
| jellyscale | `http://localhost:8420` (the API is under `/api`; its contract is at `/api/v1/contract`) |
| Identity provider | `http://localhost:1411` |

Other ports: `go run ./tools/devserver -port 8520 -provider-port 1511`.

## The people

| Person | Is |
|---|---|
| `operator` | Let in, and an operator |
| `viewer` | Let in |
| `outsider` | Not let in: the provider says "You are not allowed to access this service." |

Nobody has a password. In a second terminal, in the checkout, make a one-time login code (good once, for an hour):

```sh
go run ./tools/devserver code viewer
```

Add the same `-provider-port` if you changed it, before `code`.

**To change from one person to another,** open `http://localhost:1411/logout` in that browser and sign out, then use the next person's code. A browser still signed in at the provider signs in as that same person, asking only to allow it.

## Sign in from a browser

A web sign-in asks the provider for a passkey, so give each person one first:

1. Use a browser profile or private window for one person at a time.
2. Open the link `code` printed, and press **Add Passkey**.
3. Sign in from your app. The provider asks for the passkey (not if you added it under a minute ago) and for your consent.

If your browser can't make a passkey, Chrome's developer tools can stand in: **More tools → WebAuthn → Enable virtual authenticator environment**, then add an authenticator with resident keys and user verification. It lasts only while the developer tools stay open. Keep one person's passkey in it at a time.

### With your own web app

jellyscale has no pages of its own, and a web app must be at the same address as the API. Tell the server your development server's address, and have that forward `/api` to the server:

```sh
go run ./tools/devserver -web http://localhost:5173
```

```js
// Vite: vite.config.js
export default { server: { port: 5173, proxy: { "/api": "http://127.0.0.1:8420" } } };
```

Use `localhost`: over plain HTTP the server accepts no other name but `127.0.0.1` and `::1`, and a passkey needs the name.

### Without a web app

Open `http://localhost:8420/` (it shows an error, which is expected) and paste this into the browser's console to start a sign-in:

<!-- start -->
```js
const pageKey = crypto.randomUUID() + crypto.randomUUID();
const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(pageKey));
const challenge = btoa(String.fromCharCode(...new Uint8Array(digest))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=/g, "");
localStorage.setItem("pageKey", pageKey);
location = `/api/v1/sign-in/web?challenge=${challenge}&state=${crypto.randomUUID() + crypto.randomUUID()}`;
```

Sign in at the provider. Back at `http://localhost:8420/#code=...`, paste this to finish, then ask for what you like:

<!-- finish -->
```js
const pageKey = localStorage.getItem("pageKey");
const code = new URLSearchParams(location.hash.slice(1)).get("code");
await fetch("/api/v1/sign-in/web", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ code, pageKey }) });
const get = async (path) => (await fetch(path, { headers: { "Jellyscale-Page-Key": pageKey } })).json();
console.log(await get("/api/v1/me"));
console.log(await get("/api/v1/films"));
console.log(await get("/api/v1/shows"));
```

`await get("/api/v1/titles/<id>")` opens a title.

## Press Play

A film's link is a path at the server's own address, under `/api/stream/`, so it needs nothing set up: the `-web` forwarding of `/api` and the emulator's `adb reverse` already cover it. Your app presses Play with `POST /api/v1/playbacks`, saying what its player takes; the contract has the fields.

To try it without an app, stay in the console after finishing the sign-in above and paste this. It puts a video on the page and describes a player that takes H.264 up to 1080p in SDR, with AAC sound, in an MP4:

<!-- play -->
```js
const video = document.createElement("video");
video.controls = true;
document.body.replaceChildren(video);
const device = {
  delivery: ["file"],
  file: { containers: ["mp4"], choosesAudio: false, subtitles: [] },
  video: [{ codec: "h264", profiles: ["constrained-baseline", "main", "high"], maxLevel: 52, maxWidth: 1920, maxHeight: 1080, maxFrameRate: 60, interlaced: false, ranges: ["sdr"], dolbyVisionProfiles: [] }],
  audio: [{ codec: "aac", maxChannels: 2 }],
};
const play = async (name) => {
  const { films } = await get("/api/v1/films");
  const response = await fetch("/api/v1/playbacks", {
    method: "POST",
    headers: { "Content-Type": "application/json", "Jellyscale-Page-Key": pageKey },
    body: JSON.stringify({ titleId: films.find((film) => film.name === name).id, device }),
  });
  const answer = await response.json();
  console.log(response.status, answer);
  if (!response.ok) return;
  video.src = answer.link;
  await video.play();
};
await play("Mubbrelin");
```

**What to expect:**

- A film this player takes is sent as it is: the answer is `201` with `how.as` of `as-it-is` and a `link`, and the picture starts at once. `Mubbrelin` and `Vessimarq` do. If the browser holds it back, press the video's play button. Use a browser that plays H.264 and AAC, such as Chrome: the snippet says yours does and doesn't check.
- Any other film is refused with a `reason` and what to do about it (`action`), because nothing is converted yet: `await play("The Polyquorum")` answers `device-cannot-play` (it is not an MP4), `await play("Discavorn")` answers `cannot-play-yet` (a disc image) and `await play("Tornavequ")` answers `film-unreadable`.
- The snippet sends no reports, so the playback ends, and its link stops working, after two minutes. An app reports every `reportEveryMs`. Press Play again for a new link.

## Sign in from an Android phone emulator

The server accepts plain HTTP only on `localhost`, so forward the emulator's own `localhost` ports to your machine. Do this again after the emulator restarts:

```sh
adb reverse tcp:8420 tcp:8420
adb reverse tcp:1411 tcp:1411
```

With more than one device or emulator attached, name yours in every `adb` command: `adb -s <serial> ...` (`adb devices` lists them).

With `-web`, forward your web app's port too (`adb reverse tcp:5173 tcp:5173`) and have its server running: the server sends every sign-in to that address.

1. In your app, give the server's address as `http://localhost:8420`. The app must allow plain HTTP to `localhost`.
2. Make a login code, and open its link in the emulator's browser: `adb shell am start -a android.intent.action.VIEW -d http://localhost:1411/lc/<code>`. A one-time code stands in for a passkey here; you don't need to add one.
3. Sign in from the app. The browser asks you to allow it (the button says **Sign in**), then returns to the app.

To change person, sign out first with `adb shell am start -a android.intent.action.VIEW -d http://localhost:1411/logout`.

An Android TV app can't sign in yet.

## The films and shows

All invented, with made-up words for titles, each 30 seconds of test picture and tones.

| For | Titles |
|---|---|
| Several versions, and a cut | Vessimarq, Hadrimelk |
| Several audio languages, commentary, audio description; SRT, ASS and PGS subtitles inside; forced and hard-of-hearing marks; chapters | The Polyquorum |
| MP4 with MP4 text subtitles | Mubbrelin |
| SRT, ASS, WebVTT, PGS and VobSub files beside it, and a sound file | Sidrelloq |
| SD anamorphic MPEG-2 with VobSub inside | Dovandrelle |
| HDR10, HLG, Dolby Vision, HDR10+, AV1 | Hadrimelk, Lumagreffe, Dobravique, Tenplavo, Avtrobel |
| Sorting numbers, accents and letters; no year; parts | 2 Brindlequins, 10 Brindlequins, Éblorvane, Marquevost, Wintrelque, Jorvalune |
| Several sound tracks with names, 5.1 and 7.1 | Ombrasquet |
| 2160p | Quorvandine |
| A name in a non-Latin script | Зелмирка |
| A version that can't be used, and why | Discavorn (a disc image), Drovaquine (a disc folder), Tornavequ (not a video), Murmellisk (no picture) |
| Posters (the other titles have none) | Vessimarq, Hadrimelk, The Polyquorum, Зелмирка, Kestravolt |
| Shows: seasons, specials, a file of two episodes, an episode with no name | Kestravolt, Nuvellisk |

Dolby Vision here is only labelled as such, with no Dolby Vision data in the picture, so don't judge how a player shows it.

## If it was killed

A run ended with `kill -9`, or with the machine, can leave the server's processes still running, its containers and a folder. While no other copy is running:

```sh
pkill -f 'jellyscale-dev-[0-9]+/jellyscale '
docker rm -fv jellyscale-dev-postgres-8420 jellyscale-dev-pocketid-1411
rm -rf "${XDG_CACHE_HOME:-$HOME/.cache}"/jellyscale-dev-*
```

On macOS the folder is under `~/Library/Caches` instead. With other ports, the container names end in yours.
