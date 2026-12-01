# Sign-in through your identity provider

People sign in to Octave's apps on your identity provider's own page. jellyscale has no passwords, sign-up or invitations, and keeps no list of who may sign in: the provider decides. An account is made at a person's first sign-in, and stays theirs when their name or email changes there.

Only phone sign-in is offered today. Signing in on the web and approving a TV come later.

## What your provider must offer

Any standard provider that has all of these will do. jellyscale makes no call that is particular to one.

| It must | Why, and how to check |
|---|---|
| Publish an OpenID Connect discovery document | jellyscale reads it to find everything else. |
| Do the authorization code flow with PKCE (S256) for a confidential client | |
| Issue refresh tokens (`offline_access`) that keep a sign-in alive for as long as it is used | A device stays signed in only while the provider keeps renewing. |
| Let you limit who may use the client | This is the only list of who may sign in. Check it by signing in as a person you didn't let in. |
| Show its consent step on every request with `prompt=consent`, also with a live session there and for a trusted client | It is what stops a silent sign-in on a live session. Check: sign in on a phone, then sign in again in the same browser. The provider must ask you to allow it again. |
| Honour `prompt=login` and `max_age`, and give an `auth_time` claim | A person can be asked to prove who they are again before a TV is approved from the web (not built yet). |
| Never give one person's `sub` to another | An account is the issuer and `sub`. |
| Release a groups claim under a scope | Only if you choose operators by group. |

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
| `identity.operatorGroup` | one of these two | Members of this group are operators. |
| `identity.operators` | one of these two | Subjects (`sub`) separated by commas, no spaces: operators whatever the provider says. |

Two secrets come from the environment only, never the file:

- `JELLYSCALE_IDENTITY_CLIENT_SECRET`: the client's secret.
- `JELLYSCALE_IDENTITY_SEAL_KEY`: 32 random bytes as 43 base64url characters, which seal what jellyscale keeps from the provider. Make one with `head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '='`. Keep it apart from your database backups.

Keep `publicAddress` and `identity.issuer` the same: changing either breaks the provider's redirect until both match.

## PocketID

Supported: PocketID 2.19.3 or later, version 2 only. Tested with 2.19.3.

- A client made without a restriction admits **every** PocketID user. Restrict it to your groups.
- Leave the client's "requires reauthentication" setting off: it would ask for a passkey at every sign-in.
- Leave passkey user verification at Required, and email login codes off.
- Check the restriction by signing in as a user outside the groups. That person stays on PocketID's page ("You are not allowed to access this service."), which does not say who can give access; when they come back to Octave, the app says that.

## What each device needs

With PocketID, a phone that can make or hold a passkey: Android 9 or later with a screen lock and a passkey provider is expected. A device that can't make or hold a passkey can't sign in with PocketID. The provider must be on HTTPS for passkeys.

## What has been proven

Against PocketID 2.19.3 in disposable containers, on 2026-11-28 except the Android emulator run, which was on 2026-11-29:

- A phone sign-in with a passkey from a browser: Chromium 156 with its virtual authenticator, not a person's device. PocketID asked for the passkey, then showed its Allow screen (whose button is labelled "Sign in"), and the device was signed in.
- A second request with that provider session still live showed the Allow screen again, with no passkey.
- A phone sign-in from an Android 16 emulator (Pixel 6 image with Google Play), in its Chrome 133, with a one-time login code standing in for the passkey. PocketID took the code, then showed its own "Sign in to jellyscale" step and its Allow screen, both with a "Sign in" button, and sent the browser to the app's address. No app was installed to receive it: the code was taken from the redirect and exchanged from the computer running the emulator, and the device was signed in.
- PocketID's login code page asks for the 12-character code. A code made to last 15 minutes or less has 6 characters and does not fit it.
- PocketID took a renewal token again within a minute of renewing it. After 65 seconds it refused it, and the newest token of that sign-in with it.

**Unproven:** passkey sign-in on a real Android phone or an emulator; sign-in from Octave's apps; anything on Apple devices.

## Operators

Members of `identity.operatorGroup`, and subjects in `identity.operators`, are operators; everyone else is a viewer. Someone who signed in before `identity.operatorGroup` was set, or without the groups scope, is an operator by group only after signing in again. With an operator group set, a person who unticks Groups at the provider is not signed in and is told to sign in again.

## Staying signed in, and losing access

- A device stays signed in, without visiting the provider, until it signs out, you end it, or the person is shut out at the provider.
- Someone you remove or disable at the provider loses access on every device within an hour while the provider answers, with nothing to do in jellyscale. A provider that is down or failing is never taken as a removal.
- While the provider is down, signed-in devices keep working, nobody new signs in, and removals aren't noticed. An outage longer than the provider's sign-in life (30 days by PocketID's default) signs people out.
- Rarely, an answer from the provider is lost for good and that person is signed out. They sign in again.
- Signing out ends the device in jellyscale. The person's session at the provider stays.

The provider is told only of sign-ins and their renewals: nothing about films or what anyone watches.

## When sign-ins fail

The server's log counts refused sign-ins by reason. For `provider-unavailable`, `provider-refused` and `too-busy` it also says why, in counted per-minute lines such as `Failed the provider did not answer in signIn`, `Failed the ID token names another issuer in signInReturn`, `Failed the provider's discovery document names a non-HTTPS address in signIn`, `Failed the provider redirected to a non-HTTPS address in signInReturn`, or when a sign-in or connection bound is reached (`Failed the connection bound was reached in api`, `Failed a request header timed out in api`, `Failed a response write timed out in api`, `Failed a request timed out in createDevice`, `Failed the provider discovery bound was reached in signIn`, `Failed the provider sign-in bound was reached in signInReturn`, `Failed the sign-in request bound was reached in createDevice`). A periodic check that fails says `Could not check a sign-in at the provider` with its cause; one that renews the sign-in but cannot confirm groups says `Could not confirm operator status at the provider; keeping the last known answer`; a check pass that runs longer than its 1-minute interval says `Account checks are delayed`.

The server talks to the identity provider only over HTTPS, except plain HTTP on `localhost`, `127.0.0.1` or `::1` when `identity.issuer` itself uses plain HTTP on loopback, and refuses back-channel redirects. Per `api` replica, the server enforces a 10 s header read timeout, 15 s request read timeout, 20 s `signInReturn` backend deadline, 30 s write timeout, 32 KiB header ceiling, 1,024 concurrent TCP connections (evicting the oldest idle keep-alive connection first, then the oldest active non-verified connection — pre-header or unverified — before refusing new ones, never evicting verified signed-in requests in flight or the incoming connection), 4 concurrent `createDevice` database transactions (500 ms wait), 1 in-flight discovery fetch with a 5 s failure cooldown, cluster-wide single-use pending sign-ins, and 8 concurrent sign-in provider exchanges (ordered wait up to 2 s, queue cap 16).

## Accounts

These run from the deployment, write the database only, and work with the provider down. They need `JELLYSCALE_DATABASE_PASSWORD` and neither identity secret.

| Command | Does |
|---|---|
| `jellyscale account list --config FILE` | One tab-separated line for each account. |
| `jellyscale account off --account ID --config FILE` | Turns the account off and ends its devices at once. It stays off however the person signs in at the provider. |
| `jellyscale account on --account ID --config FILE` | Turns it on. The person signs in again. |
| `jellyscale account devices --account ID --config FILE` | Lists the account's devices: app, name, when each signed in and when it was last used (to within five minutes). |
| `jellyscale account sign-out --account ID --device DEVICE --config FILE` | Ends that device. The account and its other devices stay signed in. |
| `jellyscale account sign-out --account ID --all --config FILE` | Ends all its devices. The account stays on. |

The `check` column says whether removals and operator status at the provider are being confirmed: `ok`, `failing since <time>` (when `identity.operatorGroup` is set, operator status is also unconfirmed), `unconfirmed since <time> (operator status)`, `delayed since <time>` (when `identity.operatorGroup` is set, operator status is also unconfirmed), `not checked (other provider or client)`, `not checked (seal key changed)`, or `-` with no devices. Account commands accept account IDs in capitals or small letters.

## A device you don't recognise

An app that poses as Octave, or someone at a browser still signed in to PocketID, can start a sign-in and get it if the person presses Allow. It shows as a device. Find it with `jellyscale account devices --account ID --config FILE`: its app, its name if it gave one, when it was made and when it was last used (to within five minutes). **Save that list before you change anything:** ending devices takes them off it.

1. **If that browser may still be in someone else's hands, turn the account off first:** `jellyscale account off --account ID --config FILE`. Every new sign-in is refused at once, whatever the browser's session at PocketID, and every device ends, TVs included. Keep it off until step 5.
2. **If the person has confirmed that browser is signed out at PocketID, sign out the device:** `jellyscale account sign-out --account ID --device DEVICE --config FILE`.
3. **Check every TV signed in since the device was made** (`signedInAt` in your saved list). A TV it approved is listed like any device. If you turned the account off, every one has already ended; otherwise sign each one out.
4. **Have the person remove any passkey they don't recognise**, in their PocketID account. Someone at a signed-in browser can add one.
5. **Stop that browser signing in again.** You can't end its session at PocketID from here. The person can sign out of PocketID in that browser, and then it has no session to approve with. Otherwise keep the account off until the browser's session at PocketID has ended. PocketID's session settings give its length; whether use extends it is not yet checked, so this wait may not end on its own while someone uses the browser. Then turn the account on with `jellyscale account on --account ID --config FILE`; the person signs in again. This is the cost D-20261128-tv-approval-review accepted.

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
| Seal key changed or lost | Nobody is signed out. Removals don't reach the older devices until each person signs in again. |
| `publicAddress` or issuer | The redirect breaks until the provider and jellyscale match. |
