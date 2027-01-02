# Client contract reference

<!-- Generated from a server's live contract, read at the version the target's identity publishes, by tools/conformance. Do not edit by hand: regenerate with `go run ./tools/conformance docs -target URL` against a server. -->

Generated documentation of the published contract: every reason, action and operation a client can meet, exactly as the server states them. The conformance suite that generates this is an oracle for comparing a client by hand, not a certificate.

## Reasons

| Reason | Status | Action | Meaning |
|---|---:|---|---|
| access-changed | 410 | play-again | This playback ended because the device switched to a limited profile, household PIN protection turned on, a shared device dropped idle to a limited profile, the profile's limits tightened, a title approval was revoked or blocked, or the account was unapproved so the playback is no longer allowed. |
| account-off | 403 | ask-operator | The operator has turned this account off. |
| account-stream-limit | 409 | retry | This account already has as many live playbacks as the operator allows, on any of its profiles and devices, this device's and paused ones included. Nothing was started and no playback was ended. A playback an app leaves open counts until it is ended or has been silent for endsAfterSilenceMs, so end the one you replace first; otherwise stop a playback on another device, or wait for one to end, then try again. |
| cannot-approve | 403 | update-app | This device can't approve another. |
| cannot-convert-now | 503 | ask-operator | This server can't convert films now: no machine that converts films is running, they are being upgraded, they are set up differently, no machine can keep up with converting it, or the place made films are kept keeps failing or can't keep up. The operator's log says which, and what to change: start or add a machine that converts films, finish their upgrade, set them up alike, add a faster one, or restore the place made films are kept. |
| cannot-play-yet | 422 | choose-another | This kind of film, a disc image or disc folder, can't be played yet. |
| code-ended | 404 | reload | No TV is waiting with this code: it ran out, was cancelled or already used, or was mistyped. Read the code on the TV again; it shows a new one when the old one ends. |
| collection-changed | 409 | reload | The collection's listed titles changed before this reorder ran. Read the collection again before reordering. |
| collection-full | 409 | reload | This personal collection already holds as many titles as allowed. Remove one before adding another. |
| collection-not-found | 404 | reload | No personal collection belonging to this profile has that id. It may have been deleted or belong to another profile: read the list again. |
| conversion-stopped | 410 | play-again | Converting this film stopped. Playing again starts where the viewer was, or says why it can't. The place is kept. |
| data-cap-not-met | 422 | choose-another | Play asked for a data cap (maxBitrate) that this film can't be held under on this device: the cap is under identity's minimums.startPlayback.maxBitrate, the film's own picture is not measured to hold the cap and the film can't be re-encoded for this device, or an explicit rendition, the original included, can't be held under the cap. Without the cap it would play, the server's limit staying. An app may offer to play without the data cap, or with a higher one; the operator's log says the cause. |
| device-cannot-play | 422 | choose-another | This device can't play this film as it is, converted, or re-encoded. A film whose conversion failed for its own file is refused this way until the file changes. |
| device-not-found | 404 | reload | No device signed in as you has that id: it is already signed out, or the id is wrong. |
| failed | 500 | retry | A failure no other reason covers. The log names its cause. |
| film-changed | 410 | play-again | The film's file was replaced or touched while it played, and it hasn't been confirmed to be the same film. Play again once it is ready. |
| film-gone | 410 | reload | The film's file can no longer be found: at Play, no version of the title has a file that is there; for a playback, its file went while it played. |
| film-unreadable | 422 | ask-operator | This film's file couldn't be read. The operator's scan report says why; the operator replaces or repairs the file. |
| invalid-range | 416 | update-app | The range asked for is not in the file. Content-Range gives the file's size. |
| invalid-request | 400 | update-app | The app sent a value this server won't accept as sent. |
| last-person | 409 | reload | This is the last person the account lists, and an account always keeps one. Nobody is removed. Add another person first, or keep this one. Here reload means reading listProfiles again before acting on a person. |
| limited-profile | 403 | switch-profile | A limited profile never carries operator or account-holder management powers. Switch to an unrestricted profile to perform this action. |
| list-changed | 400 | reload | The list's order changed since this cursor was given. Read the list again from its start. |
| machines-busy | 503 | retry | Every machine that converts films is busy, or none can take the film right now while real capacity is joining and may change that. Retry after the interval in Retry-After, or play a version that needs no converting. |
| machines-too-slow | 422 | choose-another | No machine here, and no pair of machines, is fast enough to convert this film as it plays. Play another version, or ask the operator for a faster machine or a second one. |
| management-required | 403 | sign-in-again | This management action requires a fresh Web OIDC provider sign-in, opening a 15-minute management period in that browser session only. It ends on timeout, profile switch, or sign-out. |
| match-changed | 409 | reload | The title's match state or local clues changed since the match version was read. Read getTitleMatch again before applying or resetting a match. |
| match-not-found | 404 | reload | The metadata provider does not know the requested record id. Existing details and playback are unaffected. |
| metadata-provider-not-configured | 503 | ask-operator | No metadata provider key is configured on this server. Match suggestions are unavailable until the operator sets one. |
| metadata-provider-unavailable | 503 | retry | The metadata provider did not answer, refused the request, rate-limited it, or returned an invalid response. Existing details and playback are unaffected. |
| name-not-valid | 400 | update-app | The name is nothing once spaces, control characters and invisible characters are taken out. Nothing is added or renamed. Apps word this refusal by its reason and ask the viewer to enter a name with something in it; they do not show the generic update-app prompt. The action is update-app because v1 has no action for input the viewer can correct. |
| name-taken | 409 | reload | Another person on this account already has that name, ignoring letter case, or a person removed from the account still does: a removed person keeps their name until the operator purges them. Nothing is added or renamed. Here reload means reading listProfiles again before picking another name. |
| no-access | 302 | ask-operator | This person may not use jellyscale. The person who runs it can let them in. |
| not-allowed | 403 | reload | This account lists no person with that id to rename or remove: the id is unknown, malformed, another account's or of a person already removed, and each is answered alike. Nothing is renamed or removed. Here reload means reading listProfiles again before acting on a person. |
| not-offered | 404 | ask-operator | Under /api, this release doesn't offer that operation or method, or this part of the server doesn't serve it: an address that sends /api/stream/ and the rest of /api to the same part is set up wrong. |
| not-ready | 409 | retry | This film is still being got ready. Try again in a few minutes. |
| not-signed-in | 401 | sign-in | No credential, or it has ended: signed out, shut out at the provider, or for a browser missing or mismatched cookie or page key or ended by time. |
| operator-required | 403 | ask-operator | This operation is only for an operator account. |
| permission-left-out | 302 | sign-in | A permission jellyscale needs was unticked. Sign in again and leave Groups ticked. |
| picture-limit-not-met | 422 | choose-another | Play asked for a largest picture size (maxPicture) and nothing within it can be sent, though a version's own picture could be sent now if that limit alone were removed, the server's limit staying. Also given for a renditionId whose picture doesn't fit the box. With versionId, only that version counts. The refusal's playsWithout, where given, names the limits. An app may offer to play without the size limit, or with a larger one. |
| picture-not-found | 404 | reload | This title has no picture with that version. Read the title again for its pictures. |
| pin-invalid | 403 | enter-pin | The household PIN did not match. Repeated wrong attempts are rate-limited with a bounded delay up to 5 minutes; a fresh Web OIDC sign-in resets the delay immediately. |
| pin-not-valid | 400 | update-app | The household PIN must be 4 to 8 ASCII digits (0-9). |
| pin-rate-limited | 429 | retry | Too many wrong household PIN attempts. Wait the time given in Retry-After (capped at 5 minutes), or complete a fresh Web OIDC sign-in to reset the delay immediately. |
| pin-required | 403 | enter-pin | This action or protected profile requires the household PIN guard. The PIN is a household guard, not authentication; external OIDC sign-in remains authentication. |
| playback-ended | 410 | play-again | This playback has ended: it was stopped, its app stopped reporting, its device was signed out, or a ninth Play on its device replaced it. Playing again starts where the app asks. Every refused media link answers this, so a link reveals nothing; the app learns why from its report. |
| proof-other-person | 403 | sign-in | The person who proved who they are at the provider isn't the one signed in here. Nothing is approved. Prove it as yourself, or sign in here as that person. |
| provider-cannot-renew | 302 | ask-operator | The provider gave no refresh token, so it can't keep a sign-in. The operator allows offline_access. |
| provider-did-not-ask | 302 | ask-operator | The provider let the person in without asking them to prove who they are just then, or didn't say when it asked. Nothing is signed in. The operator's provider must ask again when jellyscale asks it to. |
| provider-refused | 302 | ask-operator | The provider refused jellyscale: its client secret, client or scopes are wrong. The operator fixes the connection. |
| provider-unavailable | 302 | retry | The provider can't be reached, or its answer can't be checked now. Nobody is let in meanwhile. |
| rendition-unavailable | 422 | choose-another | The server or player cannot deliver the chosen rendition for this version and device. Choose a different rendition; none was substituted. |
| request-timed-out | 408 | retry | The request took too long to arrive. Try again. |
| server-picture-limit-not-met | 422 | choose-another | The server allows no picture this large (identity's maximums.startPlayback.maxPicture) and nothing within it can be sent for this Play. The action is choose-another when another version or quality of this title fits the limit, or may once the server has read it, and ask-operator when nothing of this title can be sent within it. A cause that clears by itself keeps its own reason: where a conversion within the limit would work once converting machines are running or free, the answer is cannot-convert-now or machines-busy. It carries no playsWithout. |
| sign-in-ended | 401 | sign-in | The sign-in took too long, was already used, or doesn't match (including any mismatch when finishing a web sign-in). Start it again. |
| stream-moved | 409 | reload-playlist | The active stream moved to a new rendition. On a media link, HTTP 409 means only that the active stream moved; reload main.m3u8 and resume from the current position. |
| subtitle-preparing | 503 | retry | A live worker is actively extracting this subtitle. Retry after the interval in Retry-After. |
| title-not-found | 404 | reload | No title in the collection has that id. It may have gone: read the list again. |
| too-busy | 429 | retry | Too many requests are in progress or were sent recently. Try again shortly. |
| too-many-codes | 429 | retry | Many codes tried from this account matched no TV. Wait the time given in Retry-After, then try again. |
| too-many-collections | 409 | reload | This profile already has as many personal collections as allowed. Delete one before creating another. |
| too-many-people | 409 | ask-operator | This account already lists as many people as the operator allows, or keeps four times that many once the people removed from it are counted. Nothing is added. The operator can raise the limit, or purge removed people. |
| track-not-found | 404 | reload | The title has no matching audio or subtitle track on the requested version. Read the title again. |
| track-unavailable | 422 | choose-another | The server or player cannot deliver the chosen track. Choose a different track; none was substituted. |
| unavailable | 503 | retry | The server hasn't passed its start-up checks, or an operation's database didn't answer within the wait. |
| unknown-address | 404 | check-address | Outside /api, nothing is at this address. |
| version-not-found | 404 | reload | The title has no version with that id. Read the title again. |
| version-not-served | 404 | ask-operator | The version named isn't served. The action is ask-operator when it is newer than any served, and update-app otherwise. |
| wrong-origin | 403 | ask-operator | The browser said this request didn't come from Octave Web at the server's own address, or didn't say where it came from. Three things cause it. Octave Web was opened at another address than the server's: open it at the server's address. A proxy drops Sec-Fetch-Site (and Origin, when sent) or changes Sec-Fetch-Site, Origin or Referer: the operator fixes the proxy. The browser is too old to say: update it. Browsers say it from Chrome 76, Firefox 90 and Safari 16.4. |

## Actions

| Action | Meaning |
|---|---|
| ask-operator | The operator must change something. The same request fails until they do. |
| check-address | The address is wrong. The same address keeps failing. |
| choose-another | This can't play now on this device. Offer another rendition, data cap, version or title; the same request keeps failing until the film, the device or the server changes. |
| enter-pin | Prompt for the household PIN guard before trying again. |
| play-again | Start the playback again with Play; it starts where the app asks. |
| reload | What the app holds is out of date. Read it again before acting. |
| reload-playlist | The active stream moved to a new rendition. Reload main.m3u8 and resume from the current position. |
| retry | The same request may succeed later. Also what an app does for any action it doesn't know. |
| sign-in | Start sign-in. |
| sign-in-again | Complete a fresh Web OIDC provider sign-in to open a management period before trying again. |
| switch-profile | Switch to an unrestricted profile before performing this action. |
| update-app | Update the app. This server won't accept the request as sent. |

## Operations

| Operation | Method | Path | Who may call | Refuses with |
|---|---|---|---|---|
| addCollectionItem | POST | /api/{version}/collections/{collectionId}/items | signed-in-device | invalid-request, collection-not-found, title-not-found, collection-full, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| applyTitleMatch | PUT | /api/{version}/titles/{titleId}/match | signed-in-operator | invalid-request, title-not-found, match-not-found, match-changed, not-signed-in, limited-profile, pin-required, operator-required, wrong-origin, request-timed-out, too-busy, metadata-provider-not-configured, metadata-provider-unavailable, version-not-served, unavailable, failed |
| approveTvSignIn | POST | /api/{version}/tv-approvals/{code} | signed-in-device | invalid-request, not-signed-in, wrong-origin, sign-in-ended, proof-other-person, cannot-approve, limited-profile, pin-required, pin-invalid, pin-rate-limited, code-ended, too-many-codes, request-timed-out, version-not-served, unavailable, failed |
| contract | GET | /api/{version}/contract | anyone-with-address | version-not-served, not-offered, unavailable, failed |
| createCollection | POST | /api/{version}/collections | signed-in-device | invalid-request, too-many-collections, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| createDevice | POST | /api/{version}/devices | anyone-with-address | invalid-request, sign-in-ended, account-off, request-timed-out, too-busy, version-not-served, unavailable, failed |
| createProfile | POST | /api/{version}/profiles | signed-in-device | invalid-request, name-not-valid, name-taken, too-many-people, limited-profile, pin-required, management-required, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| deleteCollection | DELETE | /api/{version}/collections/{collectionId} | signed-in-device | collection-not-found, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| endPlayback | DELETE | /api/{version}/playbacks/{playbackId} | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| findTvApproval | GET | /api/{version}/tv-approvals/{code} | signed-in-device | not-signed-in, wrong-origin, cannot-approve, limited-profile, pin-required, code-ended, too-many-codes, version-not-served, unavailable, failed |
| finishTvSignIn | POST | /api/{version}/tv-sign-ins/finish | anyone-with-address | invalid-request, sign-in-ended, account-off, request-timed-out, too-busy, version-not-served, unavailable, failed |
| finishWebSignIn | POST | /api/{version}/sign-in/web | anyone-with-address | invalid-request, wrong-origin, sign-in-ended, account-off, request-timed-out, too-busy, version-not-served, unavailable, failed |
| getCollection | GET | /api/{version}/collections/{collectionId} | signed-in-device | collection-not-found, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| getLanguagePreferences | GET | /api/{version}/preferences/languages | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| getPicture | GET | /api/stream/{version}/pictures/{titleId}/{kind}/{pictureVersion} | anyone-with-address | invalid-request, picture-not-found, too-busy, not-offered, version-not-served, unavailable, failed |
| getPlaybackBitmapManifest | GET | /api/stream/{version}/playbacks/{link}/subtitles/{trackId}/bitmap/manifest.json | playback-link | playback-ended, not-offered, version-not-served, too-busy, subtitle-preparing, unavailable, failed, track-unavailable, track-not-found |
| getPlaybackBitmapWindow | GET | /api/stream/{version}/playbacks/{link}/subtitles/{trackId}/bitmap/windows/{window}.pack | playback-link | playback-ended, not-offered, version-not-served, too-busy, subtitle-preparing, unavailable, failed, track-unavailable, track-not-found, invalid-request |
| getPlaybackDelivery | GET | /api/{version}/playbacks/{playbackId}/delivery | signed-in-device | playback-ended, access-changed, film-changed, film-gone, conversion-stopped, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| getPlaybackFile | GET | /api/stream/{version}/playbacks/{link}/{file} | playback-link | playback-ended, invalid-range, not-offered, version-not-served, too-busy, unavailable, failed |
| getPlaybackPlaylist | GET | /api/stream/{version}/playbacks/{link}/main.m3u8 | playback-link | playback-ended, not-offered, version-not-served, too-busy, unavailable, failed |
| getPlaybackSegment | GET | /api/stream/{version}/playbacks/{link}/{stream}/{segment}.mp4 | playback-link | stream-moved, playback-ended, not-offered, version-not-served, too-busy, unavailable, failed |
| getPlaybackStreamPlaylist | GET | /api/stream/{version}/playbacks/{link}/{stream}/index.m3u8 | playback-link | stream-moved, playback-ended, not-offered, version-not-served, too-busy, unavailable, failed |
| getPlaybackSubtitle | GET | /api/stream/{version}/playbacks/{link}/subtitles/selected.vtt | playback-link | playback-ended, not-offered, version-not-served, too-busy, subtitle-preparing, unavailable, failed, track-unavailable |
| getPlaybackTextSubtitle | GET | /api/stream/{version}/playbacks/{link}/subtitles/{trackId}/text.vtt | playback-link | playback-ended, not-offered, version-not-served, too-busy, subtitle-preparing, unavailable, failed, track-unavailable, track-not-found |
| getProtection | GET | /api/{version}/protection | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| getTitle | GET | /api/{version}/titles/{titleId} | signed-in-device | title-not-found, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| getTitleMatch | GET | /api/{version}/titles/{titleId}/match | signed-in-operator | title-not-found, not-signed-in, limited-profile, pin-required, operator-required, wrong-origin, version-not-served, unavailable, failed |
| getTitleMatchSuggestionPoster | GET | /api/{version}/titles/match/posters/{posterToken} | signed-in-operator | picture-not-found, not-signed-in, limited-profile, pin-required, operator-required, wrong-origin, too-busy, metadata-provider-not-configured, metadata-provider-unavailable, version-not-served, unavailable, failed |
| getTitleMatchSuggestions | GET | /api/{version}/titles/{titleId}/match/suggestions | signed-in-operator | invalid-request, title-not-found, not-signed-in, limited-profile, pin-required, operator-required, wrong-origin, too-busy, metadata-provider-not-configured, metadata-provider-unavailable, version-not-served, unavailable, failed |
| getTitlePlayability | POST | /api/{version}/titles/{titleId}/playability | signed-in-device | invalid-request, title-not-found, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| getTrackPicks | GET | /api/{version}/titles/{titleId}/track-picks | signed-in-device | invalid-request, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| getUnconvertedPictures | POST | /api/{version}/unconverted-pictures | signed-in-device | invalid-request, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| headPlaybackFile | HEAD | /api/stream/{version}/playbacks/{link}/{file} | playback-link | playback-ended, invalid-range, not-offered, version-not-served, too-busy, unavailable, failed |
| identity | GET | /api | anyone-with-address | unavailable, failed |
| listCollections | GET | /api/{version}/collections | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listContinueWatching | GET | /api/{version}/continue-watching | signed-in-device | invalid-request, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listDevices | GET | /api/{version}/devices | signed-in-device | not-signed-in, wrong-origin, limited-profile, pin-required, version-not-served, unavailable, failed |
| listFilmFilters | GET | /api/{version}/films/filters | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listFilmLetters | GET | /api/{version}/films/letters | signed-in-device | invalid-request, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listFilms | GET | /api/{version}/films | signed-in-device | invalid-request, list-changed, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listProfileApprovals | GET | /api/{version}/profiles/{profileId}/approvals | signed-in-device | invalid-request, not-signed-in, wrong-origin, limited-profile, pin-required, management-required, not-allowed, version-not-served, unavailable, failed |
| listProfiles | GET | /api/{version}/profiles | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listShowFilters | GET | /api/{version}/shows/filters | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listShowLetters | GET | /api/{version}/shows/letters | signed-in-device | invalid-request, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listShows | GET | /api/{version}/shows | signed-in-device | invalid-request, list-changed, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| listUnreviewedTitles | GET | /api/{version}/profiles/{profileId}/approvals/unreviewed | signed-in-device | invalid-request, not-signed-in, wrong-origin, limited-profile, pin-required, management-required, not-allowed, version-not-served, unavailable, failed |
| me | GET | /api/{version}/me | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| openManagementSession | POST | /api/{version}/protection/management-session | signed-in-device | invalid-request, sign-in-ended, proof-other-person, management-required, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| removeCollectionItem | DELETE | /api/{version}/collections/{collectionId}/items/{titleId} | signed-in-device | invalid-request, collection-not-found, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| removeFromContinueWatching | DELETE | /api/{version}/continue-watching/{titleId} | signed-in-device | invalid-request, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| removeProfile | DELETE | /api/{version}/profiles/{profileId} | signed-in-device | not-allowed, last-person, limited-profile, pin-required, management-required, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| removeProfileApproval | DELETE | /api/{version}/profiles/{profileId}/approvals/{titleId} | signed-in-device | invalid-request, not-signed-in, wrong-origin, limited-profile, pin-required, management-required, not-allowed, version-not-served, unavailable, failed |
| removeProtectionPin | DELETE | /api/{version}/protection/pin | signed-in-device | invalid-request, sign-in-ended, proof-other-person, limited-profile, pin-required, management-required, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| renameCollection | PUT | /api/{version}/collections/{collectionId}/name | signed-in-device | invalid-request, collection-not-found, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| renameProfile | PUT | /api/{version}/profiles/{profileId}/name | signed-in-device | invalid-request, name-not-valid, name-taken, not-allowed, limited-profile, pin-required, management-required, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| reorderCollectionItems | PUT | /api/{version}/collections/{collectionId}/items/order | signed-in-device | invalid-request, collection-not-found, collection-changed, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| reportPlayback | POST | /api/{version}/playbacks/{playbackId}/reports | signed-in-device | playback-ended, access-changed, film-changed, film-gone, conversion-stopped, invalid-request, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| resetTitleMatch | DELETE | /api/{version}/titles/{titleId}/match | signed-in-operator | invalid-request, title-not-found, match-changed, not-signed-in, limited-profile, pin-required, operator-required, wrong-origin, too-busy, metadata-provider-unavailable, version-not-served, unavailable, failed |
| revokeProfileApprovals | POST | /api/{version}/profiles/{profileId}/approvals/revoke | signed-in-device | invalid-request, not-signed-in, wrong-origin, limited-profile, pin-required, management-required, not-allowed, request-timed-out, version-not-served, unavailable, failed |
| searchTitles | GET | /api/{version}/search | signed-in-device | invalid-request, list-changed, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| selectProfile | PUT | /api/{version}/profiles/selected | signed-in-device | invalid-request, pin-required, pin-invalid, pin-rate-limited, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| setDeviceShared | PUT | /api/{version}/devices/{id}/shared | signed-in-device | invalid-request, device-not-found, limited-profile, pin-required, management-required, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| setLanguagePreferences | PUT | /api/{version}/preferences/languages | signed-in-device | invalid-request, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| setProfileApprovals | POST | /api/{version}/profiles/{profileId}/approvals | signed-in-device | invalid-request, title-not-found, not-signed-in, wrong-origin, limited-profile, pin-required, management-required, not-allowed, request-timed-out, version-not-served, unavailable, failed |
| setProfileLimits | PUT | /api/{version}/profiles/{profileId}/limits | signed-in-device | invalid-request, not-allowed, limited-profile, pin-required, management-required, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| setProtectionPin | PUT | /api/{version}/protection/pin | signed-in-device | invalid-request, pin-not-valid, limited-profile, pin-required, management-required, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| setTitleWatched | PUT | /api/{version}/titles/{titleId}/watched | signed-in-device | invalid-request, title-not-found, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| setTrackPicks | PUT | /api/{version}/titles/{titleId}/track-picks | signed-in-device | invalid-request, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| signIn | GET | /api/{version}/sign-in | anyone-with-address | invalid-request, provider-unavailable, version-not-served, unavailable, failed |
| signInReturn | GET | /api/{version}/sign-in/return | anyone-with-address | sign-in-ended, account-off, no-access, provider-unavailable, provider-refused, provider-cannot-renew, provider-did-not-ask, permission-left-out, proof-other-person, too-busy, version-not-served, unavailable, failed |
| signOut | POST | /api/{version}/sign-out | signed-in-device | not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| signOutDevice | DELETE | /api/{version}/devices/{id} | signed-in-device | not-signed-in, wrong-origin, limited-profile, pin-required, management-required, device-not-found, version-not-served, unavailable, failed |
| startPlayback | POST | /api/{version}/playbacks | signed-in-device | not-ready, cannot-play-yet, device-cannot-play, machines-busy, machines-too-slow, data-cap-not-met, picture-limit-not-met, server-picture-limit-not-met, account-stream-limit, cannot-convert-now, film-gone, film-unreadable, version-not-found, track-not-found, track-unavailable, rendition-unavailable, title-not-found, invalid-request, pin-required, not-signed-in, wrong-origin, version-not-served, unavailable, failed |
| startTvSignIn | POST | /api/{version}/tv-sign-ins | anyone-with-address | invalid-request, request-timed-out, too-busy, version-not-served, unavailable, failed |
| verifyProtectionPin | POST | /api/{version}/protection/pin/verify | signed-in-device | invalid-request, pin-required, pin-invalid, pin-rate-limited, not-signed-in, wrong-origin, request-timed-out, version-not-served, unavailable, failed |
| webSignIn | GET | /api/{version}/sign-in/web | anyone-with-address | invalid-request, wrong-origin, provider-unavailable, version-not-served, unavailable, failed |

The full document, schemas included, is the server's contract at `GET /api/{version}/contract` (at the version its identity publishes); this page is its reasons, actions and operations, generated so the two cannot drift apart unnoticed.
