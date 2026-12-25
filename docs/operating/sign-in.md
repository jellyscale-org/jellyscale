# Sign-in through your identity provider

People sign in to client apps (such as Octave) on your identity provider's own page. jellyscale has no passwords, sign-up or invitations, and keeps no list of who may sign in: the provider decides. An account is made at a person's first sign-in, and stays theirs when their name or email changes there.

Phone and web sign-in are offered today. A TV signs in by a code a signed-in person approves ([Approving a TV](#approving-a-tv)).

## What your provider must offer

Any standard provider that has all of these will do. jellyscale makes no call that is particular to one.

| It must | Why, and how to check |
|---|---|
| Publish an OpenID Connect discovery document | jellyscale reads it to find everything else. |
| Do the authorization code flow with PKCE (S256) for a confidential client | |
| Issue refresh tokens (`offline_access`) that keep a sign-in alive for as long as it is used | A device stays signed in only while the provider keeps renewing. |
| Let you limit who may use the client | This is the only list of who may sign in. Check it by signing in as a person you didn't let in. |
| Show its consent step on every request with `prompt=consent`, also with a live session there and for a trusted client | It is what stops a silent sign-in on a live session. Check: sign in on a phone, then sign in again in the same browser. The provider must ask you to allow it again. |
| Honour `prompt=login` and `max_age=0`, and give an `auth_time` claim | Web sign-in asks the provider for fresh proof on every sign-in and refuses the return as `provider-did-not-ask` if `auth_time` is missing or not fresh. Approving a TV from a browser uses it too. |
| Never give one person's `sub` to another | An account is the issuer and `sub`. |
| Release a groups claim under a scope | Only if you choose operators by group. |

## Tested identity providers

Any standard OIDC provider meeting the requirements above works with jellyscale. The providers below have been verified:

| Provider | Version | Verification | Covered | Not covered or limitations |
|---|---|---|---|---|
| PocketID | `2.19.3+` (v2) | CI | Discovery, authorization code + PKCE (S256), refresh-token renewal, `prompt=login`/`max_age=0`/`auth_time`, passkeys, group restriction, TV-code approval | See [PocketID](#pocketid) below |
| Keycloak | `26.8.2` | Playwright | Web sign-in, discovery, authorization code + PKCE (S256), client restriction, fresh login proof with `auth_time`, group claims, TV-code approval | Refresh-token renewal not separately run |
| Zitadel | `v4.22.0` | Playwright | Web sign-in, discovery, authorization code + PKCE (S256), fresh login proof with `auth_time`, TV-code approval | Refresh-token renewal not separately run; embedded Login V1 lacks native consent and group claims |

## Set up the provider first

Do this before anyone signs in.

- A confidential client.
- Redirect address, exactly: `{publicAddress}/api/v1/sign-in/return`.
- Scopes `openid profile email offline_access`, plus your groups scope if you set `identity.operatorGroup`.
- PKCE with S256.
- The groups that may use the client.

## Configure jellyscale

These keys go in the configuration file every role reads.

| Key | Required | Value |
|---|---|---|
| `publicAddress` | yes | The address apps and browsers reach jellyscale at: `https://`, no path, query or fragment. `http://` only for localhost, 127.0.0.1 or ::1. |
| `identity.issuer` | yes | The provider's address, with its discovery document under it: `https://` (`http://` only as above), no query or fragment. |
| `identity.clientId` | yes | The client's id. |
| `identity.groupsScope` | no, `groups` | The scope that releases the groups claim. |
| `identity.groupsClaim` | no, `groups` | The claim that holds the groups. |
| `identity.nameClaim` | no, `name` | The claim of the ID token that holds the person's display name, such as `given_name`. |
| `identity.operatorGroup` | one of these two | Members of this group are operators. |
| `identity.operators` | one of these two | Subjects (`sub`) separated by commas, no spaces: operators whatever the provider says. |

`identity.nameClaim` names a top-level claim the provider puts in the ID token under the scopes above; jellyscale does not ask the provider's user-info address for it. Its value is cleaned and cut at 128 Unicode code points (not UTF-16 code units or UTF-8 bytes). Client apps may show it before anyone picks who is watching, and the first person of a new account starts with it. It is read at each sign-in, so a changed name shows from that person's next sign-in and renames no one already added. An account whose provider gives no value has no display name. jellyscale publishes no email address, and `email` is refused here in any case; name a claim that holds a name. Every role and command that reads the file refuses a key its release doesn't know: upgrade all of them before you add the line, and remove the line before rolling back.

Two secrets come from the environment only, never the file:

- `JELLYSCALE_IDENTITY_CLIENT_SECRET`: the client's secret.
- `JELLYSCALE_IDENTITY_SEAL_KEY`: 32 random bytes as 43 base64url characters, which seal what jellyscale keeps from the provider. Make one with `head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '='`. Keep it apart from your database backups: a restore puts the same key back from separate keeping, and a different key leaves devices signed in but unchecked until each person signs in again ([backup-restore-and-removal.md](backup-restore-and-removal.md)).

Keep `publicAddress` and `identity.issuer` the same: changing either breaks the provider's redirect until both match.

## Addresses, HTTPS and reverse proxies

- **A host name of its own.** A web client (such as Octave Web) works only at `publicAddress`, and jellyscale must have its host name to itself — not a path on a host name shared with another service. Nothing else may be served at the same scheme, host and port, except your web client (see below), because no browser can separate two services on one origin. A service on another port of the same host is kept out by the page key and the single-use finish code, but browsers still send cookies across ports of the same host, so a separate host name is the safe setup.
- **HTTPS everywhere off the machine.** Both `publicAddress` and `identity.issuer` must be `https://`; plain `http://` is accepted only for the server's own device (`localhost`, `127.0.0.1` or `::1`). The server never sends a phone or browser to a plain-HTTP address elsewhere: it refuses to start with a plain-HTTP non-loopback `publicAddress` (explaining that over plain HTTP a sign-in crosses the network readable and passkeys do not work) or `identity.issuer`, and if the provider's discovery document names a plain-HTTP address off loopback it refuses sign-ins at run time as `provider-unavailable`.
- **Supported browsers.** Browsers must send `Sec-Fetch-Site`: Chrome 76, Firefox 90 and Safari 16.4 or later. An older browser receives `wrong-origin`.
- **What a reverse proxy must pass unchanged:** `Cookie`, `Set-Cookie`, `Origin`, `Referer`, `Sec-Fetch-Site`, `Content-Type`, `Jellyscale-Page-Key`, `Authorization`, `Range` and `If-Range`. The proxy must not cache `/api`, add `Access-Control-*` headers, or serve anything else on jellyscale's host name, except your web client. The proxy may serve a compatible web client release (such as Octave Web) at every path outside `/api`, `/tv` included, with that client's Content-Security-Policy header. It still passes everything under `/api` to jellyscale unchanged, and adds none of the web client's headers to it. It may end HTTPS and rewrite `Host`: jellyscale uses `publicAddress` for return addresses, origin checks and setting `Secure` on cookies. Dropping `Sec-Fetch-Site` (when `Origin` is not sent, or on sign-in start), or changing `Sec-Fetch-Site`, `Origin` or `Referer` to another origin, causes `wrong-origin` refusals.
- **What access logs hold.** For a web sign-in, server and proxy access logs record the start request's `challenge` (a SHA-256 hash), its `state` and the `return` path (which may name a title), plus the provider's own single-use `code` and `state` on the return (which cannot be redeemed without the server's sealed pending cookie and PKCE verifier). Access logs never hold jellyscale's finish code (it travels only in a URL fragment) or the page key and cookies (they travel in request bodies and headers). For a TV's approval, they also record the TV's code: it reaches the server in the web sign-in start's `approve` query and in the path of an approval (`/api/v1/tv-approvals/{code}`). A code lives ten minutes and approves one TV once, so a logged code is of no use once its TV is approved or it has ended. Proxies are expected not to log cookies or request bodies.

## PocketID

Supported: PocketID 2.19.3 or later, version 2 only. Tested with 2.19.3.

- A client made without a restriction admits **every** PocketID user. Restrict it to your groups.
- Leave the client's "requires reauthentication" setting off: it would ask for a passkey at every sign-in.
- Leave passkey user verification at Required, and email login codes off.
- Check the restriction by signing in as a user outside the groups. That person stays on PocketID's page ("You are not allowed to access this service."), which does not say who can give access; when they come back to the client, the app says that.

## What each device needs

With PocketID, a phone that can make or hold a passkey: Android 9 or later with a screen lock and a passkey provider is expected. A device that can't make or hold a passkey can't sign in with PocketID. The provider must be on HTTPS for passkeys.

## What has been proven

Against PocketID 2.19.3 in disposable containers, on 2026-11-28 except the Android emulator run, which was on 2026-11-29:

- A phone sign-in with a passkey from a browser: Chromium 156 with its virtual authenticator, not a person's device. PocketID asked for the passkey, then showed its Allow screen (whose button is labelled "Sign in"), and the device was signed in.
- A second request with that provider session still live showed the Allow screen again, with no passkey.
- A phone sign-in from an Android 16 emulator (Pixel 6 image with Google Play), in its Chrome 133, with a one-time login code standing in for the passkey. PocketID took the code, then showed its own "Sign in to jellyscale" step and its Allow screen, both with a "Sign in" button, and sent the browser to the app's address. No app was installed to receive it: the code was taken from the redirect and exchanged from the computer running the emulator, and the device was signed in.
- PocketID's login code page asks for the 12-character code. A code made to last 15 minutes or less has 6 characters and does not fit it.
- PocketID took a renewal token again within a minute of renewing it. After 65 seconds it refused it, and the newest token of that sign-in with it.

**Unproven:** passkey sign-in on a real Android phone or an emulator; sign-in from client apps (such as Octave); anything on Apple devices.

## Operators

Members of `identity.operatorGroup`, and subjects in `identity.operators`, are operators; everyone else is a viewer. Someone who signed in before `identity.operatorGroup` was set, or without the groups scope, is an operator by group only after signing in again. With an operator group set, a person who unticks Groups at the provider is not signed in and is told to sign in again.

## Staying signed in, and losing access

- **Web sign-ins** end after **14 days unused** and **30 days at most** after signing in, however much they are used. Both limits are fixed, not settings. A viewer whose sign-in has ended is told they are signed out and offered sign-in; neither the server nor a web client says why.
- Web sign-ins are listed among devices (`app` `web`) and signed out from the device list or with `account sign-out` like any other device.
- Signing in again in a browser asks for a passkey or the provider's other proof (`prompt=login` and `max_age=0`, requiring a fresh `auth_time`; otherwise the server refuses `provider-did-not-ask`). PocketID 2.19.3 asked for the passkey every time in Chromium and Firefox, also a few seconds after the last passkey sign-in. The remaining limit: someone with developer tools at a browser still signed in to the provider can still run the phone sign-in flow and make a lasting phone sign-in (`android-mobile` or `apple-mobile`) with Allow alone; it shows in the device list as a phone device.
- **Phones** do not ask for proof again: a browser still signed in to the provider asks only for Allow. To sign in as someone else on a phone, or after being refused, sign out at the provider first.
- A phone stays signed in, without visiting the provider, until it signs out, you end it, or the person is shut out at the provider.
- Someone you remove or disable at the provider loses access on every device (web sign-ins included) within an hour while the provider answers, with nothing to do in jellyscale. A provider that is down or failing is never taken as a removal.
- While the provider is down, signed-in phones keep working, browsers keep working within their 14-day unused and 30-day limits, nobody new signs in, and removals aren't noticed. An outage longer than the provider's sign-in life (30 days by PocketID's default) signs people out.
- Rarely, an answer from the provider is lost for good and that person is signed out. They sign in again.
- Signing out ends the device in jellyscale. The person's session at the provider stays.

### Limits that remain for browsers

- A malicious browser extension with access to jellyscale's site can read both HttpOnly cookies and the page key, and so can take a web sign-in. Nothing a server does prevents that.
- Script injected into a web client's page, combined with a hostile service on another port of the same host, holds both halves of a web sign-in. Either alone does not.
- Safari removes script-writable storage (including the page key) after seven days of browser use without visiting the site; there, a web sign-in would effectively end after seven days unused rather than fourteen (unverified).

The provider is told only of sign-ins and their renewals: nothing about films or what anyone watches.

## When sign-ins fail

The server's log counts refused sign-ins by reason. For `provider-unavailable`, `provider-refused` and `too-busy` it also says why, in counted per-minute lines such as `Failed the provider did not answer in signIn`, `Failed the ID token names another issuer in signInReturn`, `Failed the provider's discovery document names a non-HTTPS address in signIn`, `Failed the provider redirected to a non-HTTPS address in signInReturn`, or when a sign-in or connection bound is reached (`Failed the connection bound was reached in api`, `Failed a request header timed out in api`, `Failed a response write timed out in api`, `Failed a request timed out in createDevice`, `Failed the provider discovery bound was reached in signIn`, `Failed the provider sign-in bound was reached in signInReturn`, `Failed the sign-in request bound was reached in createDevice`, `Failed the TV sign-in request bound was reached in finishTvSignIn`, `Failed the TV code bound was reached in startTvSignIn`, `Failed another TV start was counting the waiting codes in startTvSignIn`). A periodic check that fails says `Could not check a sign-in at the provider` with its cause; one that renews the sign-in but cannot confirm groups says `Could not confirm operator status at the provider; keeping the last known answer`; a check pass that runs longer than its 1-minute interval says `Account checks are delayed`.

One replica at a time checks sign-ins. A replica frozen while it checks (a suspended or stalled machine) whose connection to Postgres still stands keeps that turn, and no sign-in is checked until it resumes or its connection ends; `jellyscale account list` then says `delayed since`. Restart that replica. Signing in, and everything else, goes on through the others.

The server talks to the identity provider only over HTTPS, except plain HTTP on `localhost`, `127.0.0.1` or `::1` when `identity.issuer` itself uses plain HTTP on loopback, and refuses back-channel redirects. Per `api` replica, the server enforces a 10 s header read timeout, 15 s request read timeout, 20 s `signInReturn` backend deadline, 30 s write timeout, 32 KiB header ceiling, 1,024 concurrent TCP connections (evicting the oldest idle keep-alive connection first, then the oldest active non-verified connection — pre-header or unverified — before refusing new ones, never evicting verified signed-in requests in flight or the incoming connection), 4 concurrent `createDevice` and `finishWebSignIn` database transactions (500 ms wait), 4 concurrent `startTvSignIn` and `finishTvSignIn` requests (500 ms wait), 1 in-flight discovery fetch with a 5 s failure cooldown, cluster-wide single-use pending sign-ins, and 8 concurrent sign-in provider exchanges (ordered wait up to 2 s, queue cap 16).

## Approving a TV

A TV shows a short code and where to approve it: `{publicAddress}/tv`, the web client's approval page. The person opens that page in a browser where they can use a passkey, or approves the code from a signed-in phone app. Nothing is typed on the TV. Once approved, the TV is signed in as that person.

### The browser check

Approving from a browser asks the provider for proof just then (`prompt=login` and `max_age=0`, requiring a fresh `auth_time`, as web sign-in does), The proof approves that one code, once, by that person, from that browser, within 5 minutes of the provider's return to the server. It is a check, not a guarantee. On PocketID:

- In Chromium and Firefox against PocketID 2.19.3, PocketID asked for the passkey on every approval, also a few seconds after the browser signed in with one.
- Someone at a browser still signed in to PocketID can add a passkey of their own there and pass.
- A shorter PocketID session narrows the second: PocketID's Session Duration setting (60 minutes by default) is how long a browser left signed in there stays signed in unattended. It does nothing about the first.
- PocketID 2.19.3 records each added passkey in its audit log as **Passkey Added**, with the passkey's name, the address and the browser it came from. The person sees their own under Settings, Audit Log; an admin sees everyone's on its Global tab. The entry was seen through PocketID 2.19.3's admin API.

A proof that fails, or that the person leaves unfinished at the provider, approves nothing; it ends by itself, and so does the TV's code.

A person who starts from a TV's code in a browser that isn't signed in yet is asked once: the sign-in carries the proof. PocketID 2.19.3 asked for the passkey once (Chromium and Firefox, virtual passkeys). The order is: sign in, see the TV asking, press Approve.

The trade-off: for up to 5 minutes after the provider's return, someone who takes over that browser could approve the one TV code the proof was made for, once, as that person. The screen showing the TV and its warning, and the press of Approve, are the protection against a code someone sent the person.

The proof is carried in the address's fragment, so it never reaches the server or a `Referer`, but it may stay in the browser's history. It ends in 5 minutes and works only with that browser's cookie and page key. The fresh-ask check trusts the `auth_time` the provider reports; a provider that reports it falsely defeats the check. A provider that doesn't ask the person at all approves nothing.

### Phones approve without proof

Phone apps approve a code with no proof. That widens the remaining limit under [Staying signed in](#staying-signed-in-and-losing-access): someone at a browser still signed in to the provider can make a phone sign-in with Allow alone, and that phone can approve TVs. Each shows in the device list.

### The device list

- A TV approved this way is listed in `account devices` as `android-tv`, and signed out like any device. It stays signed in until it is signed out, the account is turned off, or the person is shut out at the provider; it has no web sign-in's limits. Its name and app are what the TV said of itself.
- If the TV never got the answer that signed it in (it was switched off, or the connection dropped), it starts again with a new code, and an unused device is left in the list, whose last use equals its sign-in. Sign it out.
- A TV can't approve another device.

### Bounds

- A code lives 10 minutes.
- At most 1,000 codes wait at once, across all replicas. When that is reached, the log says `Failed the TV code bound was reached in startTvSignIn`, TVs show that they can't sign in now and try again by themselves, and strangers can keep it full for as long as they keep trying, plus up to 10 minutes.
- You may add a per-address request limit on `POST /api/v1/tv-sign-ins` at your proxy. It is optional, never required.
- Each replica handles 4 TV starts and polls at once (500 ms wait), apart from everything else it serves: a flood of them blocks only TV sign-ins, and the TVs turned away are told to try again in a second.
- An account that tries 10 different codes in 10 minutes that match no TV must wait until its oldest is 10 minutes old before trying another. Each code counts once. A code a TV really held in the last 10 minutes is no miss: one the person already approved, a second tap, or one that ended while they typed it. The count is that account's own: nobody else's tries stop a person approving their own TV.

### Access logs

Access logs hold TV codes: in the paths of `/api/v1/tv-approvals/{code}`, and in the `approve`, `proveFor` and `return` queries of a browser's proof. A code alone signs no one in: approving needs a signed-in person, and collecting needs the TV's own secret.

## Accounts

These run from the deployment, write the database only, and work with the provider down. They need `JELLYSCALE_DATABASE_PASSWORD` and neither identity secret.

| Command | Does |
|---|---|
| `jellyscale account list --config FILE` | One tab-separated line for each account. |
| `jellyscale account view --config FILE` | Lists every account with at least one signed-in device, with every profile it holds and each of its live devices, in three tab-separated sections. |
| `jellyscale account off --account ID --config FILE` | Turns the account off and ends its devices at once. It stays off however the person signs in at the provider. |
| `jellyscale account on --account ID --config FILE` | Turns it on. The person signs in again. |
| `jellyscale account devices --account ID --config FILE` | Lists the account's devices: app, name, when each signed in and when it was last used (to within five minutes). |
| `jellyscale account sign-out --account ID --device DEVICE --config FILE` | Ends that device. The account and its other devices stay signed in. |
| `jellyscale account sign-out --account ID --all --config FILE` | Ends all its devices. The account stays on. |

`jellyscale account view --config FILE` prints three tab-separated sections (blank lines separate them):

```text
accounts:
id	issuer	subject	name	email	state	isOperator	devices	check

profiles:
id	account	name

devices:
id	account	profile	app	name	signedInAt	lastUsedAt
```

Each `accounts:` line is an account with at least one live device, with the same columns as `account list`. `profiles:` lists every person those accounts list (a removed person is left to `jellyscale people list`). `devices:` lists each signed-in device with its current profile, app and name, and its sign-in and last-use times in UTC. It shows no watched place or played mark, profile preference or kept track pick, credential, provider token, network or location fact. Accounts with no signed-in device are left to `account list`.

The `check` column says whether removals and operator status at the provider are being confirmed: `ok`, `failing since <time>` (when `identity.operatorGroup` is set, operator status is also unconfirmed), `unconfirmed since <time> (operator status)`, `delayed since <time>` (when `identity.operatorGroup` is set, operator status is also unconfirmed), `not checked (other provider or client)`, `not checked (seal key changed)`, or `-` with no devices. Account commands accept account IDs in capitals or small letters.

## Removed people

Any signed-in device of an account can remove a person from it. The person is hidden from every list and picker, not deleted: their name, language choices, kept track picks and places stay kept until you purge them. Until then the name stays taken in the account, and they count toward the most people an account keeps (four times [`people.profileLimit`](configuration.md#configuration), removed ones included) but no longer toward `people.profileLimit` itself. A playback of theirs that is running keeps running and keeps moving their place, and devices that acted as them act as the account's earliest remaining person.

These run from the deployment like the account commands: they write the database only, work with the provider down, and need `JELLYSCALE_DATABASE_PASSWORD` and neither identity secret.

| Command | Does |
|---|---|
| `jellyscale people list --config FILE` | One tab-separated line for each removed person not yet purged, after the header `id`, `account`, `name`, `removedAt` (UTC), the earliest removal first. |
| `jellyscale people purge --profile ID --config FILE` | Deletes that removed person and what was kept of them. It cannot be undone. |

A purge refuses a person their account still lists and a person with a live playback; wait for the playback to end, or end it with `jellyscale playback stop` ([Playing films](playback.md)), and run the purge again. Otherwise, in one transaction, it deletes the person with their language choices and kept track picks, their places and playbacks, and the TV sign-ins they approved (a TV they approved that has not yet signed in must start again); devices still on them move to the account's earliest remaining person; the made segments stay, but the record of who watched them no longer names the person. Their name and their room under the limits are free for the account at once. A playback's record is deleted seven days after it ends whether or not its person is purged.

## A device you don't recognise

An app that poses as a trusted client, or someone at a browser still signed in to PocketID, can start a sign-in and get it if the person presses Allow. It shows as a device. Find it with `jellyscale account devices --account ID --config FILE`: its app, its name if it gave one, when it was made and when it was last used (to within five minutes). **Save that list before you change anything:** ending devices takes them off it.

1. **If that browser may still be in someone else's hands, turn the account off first:** `jellyscale account off --account ID --config FILE`. Every new sign-in is refused at once, whatever the browser's session at PocketID, and every device ends, TVs included. Keep it off until step 5.
2. **If the person has confirmed that browser is signed out at PocketID, sign out the device:** `jellyscale account sign-out --account ID --device DEVICE --config FILE`.
3. **Check every TV signed in since the device was made** (`signedInAt` in your saved list). A TV it approved is listed like any device. If you turned the account off, every one has already ended; otherwise sign each one out.
4. **Have the person remove any passkey they don't recognise**, in their PocketID account. Someone at a signed-in browser can add one.
5. **Stop that browser signing in again.** You can't end its session at PocketID from here. The person can sign out of PocketID in that browser, and then it has no session to approve with. Otherwise keep the account off until the browser's session at PocketID has ended. PocketID's session settings give its length; whether use extends it is not yet checked, so this wait may not end on its own while someone uses the browser. Then turn the account on with `jellyscale account on --account ID --config FILE`; the person signs in again.

What PocketID 2.19.3 allows:

| Step | PocketID 2.19.3 |
|---|---|
| Turn the account off here | Yes. Every new sign-in is refused, whatever the browser's session at PocketID. |
| Sign the device out here, and any TV it approved | Yes. |
| The person removes an unknown passkey | Not checked on 2.19.3. A way for the person to delete their own passkey was found in PocketID's current source. |
| End that browser's session from here | No. No way was found in PocketID's source, and its admin screens were not checked. |
| Disable the person at PocketID | Yes. Whether a sign-in already under way is refused was not checked, so don't rely on it alone. |

## Changing the connection

| Change | Effect |
|---|---|
| Client secret | Update `JELLYSCALE_IDENTITY_CLIENT_SECRET` and restart. Checks resume. |
| Client ID | Nobody is signed out. Removals don't reach older devices until each person signs in again; `account sign-out --all` ends them at once. |
| Seal key changed or lost | Nobody is signed out. Removals don't reach the older devices, and operator status from provider groups drops, until each person signs in again. |
| `publicAddress` or issuer | The redirect breaks until the provider and jellyscale match. |
