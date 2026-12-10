# Product

What jellyscale should be: the product and its direction, nothing else. It says what viewers and operators get, never how it is built; how is for the design to decide. A design is right when it moves the product toward what is written here.

## What jellyscale is

A self-hosted streaming service for a private collection of films and shows, shared with a household, friends and family, or a community. It spreads across machines, survives losing any one of them, keeps its films on local disks or in object storage, and gives its viewers an experience designed for them, at home or far away on a weak connection.

jellyscale is the server: it provides the capabilities, and each client builds the experience it wants from them. Octave is its primary, first-class client: a separate product, with its own owner, plan and releases, whose native apps run on Android TV, Android phones, the web and Apple's phones and tablets. The API is designed for the best viewer experience, Octave's first, and documented so that anyone can build a client against it. Each release of jellyscale ships a specific, tested release of Octave Web.

jellyscale is new software. It is not a stand-in for another server, and nothing is built because another server has it.

## Who it's for

**Deployers**, who install and upgrade jellyscale on their own Kubernetes cluster, from plain manifests or a Helm chart, with Postgres and an identity provider they run or choose. They want a server they set up once and then mostly forget. Without an identity provider jellyscale can't be used.

**Operators**, who run one private collection for a household, friends and family, or a community, from Octave's admin area, with as many people watching at once as they want, many of them from outside the home over the operator's own upload. In a household the deployer and the operator are often one person; in a larger community they may be different people.

**Viewers**, who are not technical and never need to be. They see only the app they watch in, usually Octave, on a TV, a phone, a laptop or a browser.

**Client developers**, Octave's team first, who build apps on jellyscale's API. They want a reference they can read and try, a guide, a server to build against, and to know what stays stable when a server is upgraded.

## The experience

When a design or a task would trade any part of this away, that is a decision for the product manager, recorded, never a quiet exception.

### The viewer

A viewer opens Octave, signs in, and finds their films and shows. They never need to know jellyscale exists.

- **Any film plays, and plays well.** A 4K HDR disc rip with Dolby Vision and image subtitles, an old DVD rip, an AV1 web release, a film kept as a disc image or a disc folder: each plays on the device in their hand, with the audio and subtitles they chose. No codec, HDR format or subtitle kind is second-class.
- **The picture follows the connection.** At home the film plays as it is. On a weak or crowded connection the picture steps down to a lighter version and back up when it can, while the film keeps playing. A viewer can override it at any time: pick a quality and it stays until they choose automatic again. The versions are the original, always the best, and a few lighter steps below it. 720p is the usual floor; 480p is offered only for a film whose own picture is SD, or when nothing higher keeps it playing. No step is larger than the film itself.
- **The picture is as good as the device and the connection allow.** A film the device can play is sent as it is. One it can almost play has only the part it can't handle converted. Only when nothing else works is the picture re-encoded, and an HDR film then looks right on an ordinary screen.
- **Their languages come first.** A viewer chooses the language they listen in and the language they read, once, and every film on every device starts that way where it can. Changing audio or subtitles mid-film is quick, doesn't restart the picture, and never costs picture quality. A track they pick for a film is the one it starts with when they come back. A viewer who wants shorter menus can hide tracks in languages they don't use; a film is never left without sound, and one switch brings every track back.
- **Play starts in seconds and keeps up.** The next episode and a film they are about to resume are ready before they press Play.
- **Seeking and resuming just work.** Jump anywhere and the picture, sound and subtitles are right from the first frame, with a preview of where they are jumping to. Stop on the TV and carry on from the phone at the same moment.
- **Failures are invisible.** A machine that dies mid-film costs at most a moment of buffering, never the stream, the place in the film or the subtitles.
- **What can't be done is said plainly.** When a film can't play now, or part of it can't be made, the viewer is told what happened and what they can do, in words they understand. Never a frozen picture, never a generic error.
- **They can see what they get:** whether a film plays as it is or what is converted, and why, and which quality they are watching.
- **Their place is always one press away.** Each person has one watch history, whichever device or version they watched. Continue watching, with each show's next episode, is the same on every device, and a title can be taken off it without losing the place.
- **They hear when something new arrives.** A new episode of a show they follow is marked in the app. A viewer who turns it on also gets a notification that says only that something new is waiting.
- **Finding something to watch is easy.** Films and Shows are the ways in, each holding everything the viewer may see, however the operator keeps the files. A short home, the whole collection one press away with sorting and filters, and search that finds a title from its first letters and says plainly when the collection doesn't have it. Then: their own list, collections, more like a title with the reason shown, artwork and the people in a title, chapters, previews while seeking, intro skipping, and a title's teaser, playing while they rest on it, never a multi-minute trailer and never flashing in a way that can harm. Collections are those the operator makes by hand, such as one for a holiday or of favourites, and the genres, and a viewer can sort and filter them. A viewer can save a filter under a name, such as a mood for the night (genres, how long, how old, a time to finish by), and pick it again on any device; saved filters are the viewer's own. A fresh install comes with a starter set of moods, the same for every viewer, which the operator can edit, hide and add to. Several files of one film are one title.
- **What they watch stays theirs.** Nothing shows one viewer what another watched.
- **Joining and signing in are easy and safe.** A viewer signs in through the operator's identity provider; jellyscale has no passwords and makes no identities of its own, and passkeys and other strong sign-in come from that provider. PocketID is the first provider it is built and tested against, and any standard provider that can do what jellyscale's documentation asks works, limiting who may use jellyscale among it. Only the people the operator lets in can sign in, and a new friend gets exactly what the operator chose from their first sign-in. A TV is approved from a phone, by scanning or typing the code it shows, after signing in, on one calm screen that shows the TV asking and asks them to go on only if that TV is in front of them, where Approve approves it, and never by typing a password with a remote. A phone or TV stays signed in until the viewer or the operator signs it out, or the operator shuts the person out at the provider. A browser's sign-in also ends after 14 days unused and 30 days at most, or sooner if the browser clears what a page stores, and the viewer then proves who they are again. A viewer can see and sign out each of their devices. A shared TV holds the household's profiles, each with its own history, languages and limits; a child's profile needs no account at the provider, and a profile can ask for a PIN.
- **They see only what they may.** Each viewer sees only what the operator allows, everywhere: lists, search, counts, recommendations and every media request. The operator can set the hours a profile may watch and how many streams an account may play at once, and a viewer outside them is told why.
- **Watching together works.** A group can watch the same film in step, and a viewer can move what they are watching to another of their devices.
- **Their app keeps working.** An Octave app the viewer hasn't updated keeps working after the server is upgraded.

### The deployer

- **Installing is boring.** Plain manifests and a Helm chart, either one enough, a Postgres, the operator's identity provider, and storage chosen for each place films are kept, local disks or S3-compatible object storage, with neither second-class. A fresh install opens in a browser. Stable addresses viewers reach at home and away, each on a host name of its own, for jellyscale and for the identity provider, are all the network it asks for. An operator may also turn on a plain home address for TV and phone apps at home, such as the server's address on the home network: off unless they do, with the risk said plainly; signing in and Octave Web stay on jellyscale's own address. How it is deployed (where the films are, the database, the address, the identity provider) is configuration kept with the manifests.
- **Everything is explained.** A documentation site, with pictures of Octave, says what a deployer, an operator, a viewer and a client developer need to know: installing and upgrading, each identity provider it is tested with and how to set it up, running the collection, watching, and building a client. It describes the release it comes with.

### The operator

- **Running it is done from the app.** What shapes viewers' experience is set by the operator in an admin area in Octave: default languages, collections, the moods viewers start with, profiles, who may see what, viewing hours and stream limits, the upload share and the highest quality a person gets away from home, the storage budget, versions made ahead and filling in from The Movie Database and TheTVDB. How films are converted is otherwise automatic, with nothing to tune or switch off. A change acts without a restart, each setting has one home, deployment or admin area, and a fresh install works before anything is set. The identity provider says who may sign in and who is an operator, and only an operator reaches the admin area.
- **The operator is never locked out.** While the identity provider is down, phones and TVs already signed in keep watching, and so do browsers within their limits of 14 days unused and 30 days at most. A provider that is misconfigured, changed or replaced is put right from the deployment, without losing anyone's account, history or settings, and nothing gets anyone signed in without a provider.
- **New films just appear.** A film added to storage shows up soon after, and one removed or renamed keeps everyone's history, with nothing for the operator to do.
- **Growing is adding machines.** Each part scales on its own, and more viewers or heavier films are met by more machines, not a bigger one. It uses the hardware the operator gives it.
- **The upload is shared fairly.** The operator says how much of their upload remote viewers may use. When it is full, streams step down to fit instead of anyone being refused, and the household comes before friends, and friends before a community. The operator can also set the highest quality a person gets away from home, and that person is told why.
- **Storage stays bounded.** The collection is stored once, as it is. Everything made from it is made when a viewer needs it, kept while it is used, and held within a budget the operator sets. An operator who would rather spend storage than make viewers wait can have versions made ahead, for the titles and qualities they pick; it is off until they turn it on, and it never slows anything a viewer is waiting for.
- **Nothing breaks the viewers' evening.** Upgrades, a lost machine and a database failover happen without interrupting anyone.
- **Nothing is hidden.** They can see who is watching what, how it is delivered and why, and follow any one playback from Play to its last moment. Every failure is reported with its reason.
- **Access is enforced everywhere.** No film, and nothing personal, is reached without a signed-in person who is allowed it. Posters, backdrops and photos of the people in a film may be public; a picture taken from a film or out of its file is reached only by a signed-in person's app, through a link that works for a short time. A link to a film can't be used to act as the viewer, and stops working when its playback ends.
- **Their data is theirs.** Backups are the Postgres and the stores they already back up. Nothing is imported from another media server; whether that is ever offered is not decided. A title's information, artwork and the people in it come from files beside the films, including those a download manager writes. An operator who turns it on can have what those files lack, or a collection with no such files, filled in from The Movie Database and TheTVDB: each off until they do, the files always winning over what is fetched, what a person chooses winning over both, the right film or show found from the film itself, and nothing to upload or identify by hand except what is truly unclear. The identity provider learns that someone signs in, never what they watch. Otherwise nothing about a film or a viewer leaves the operator's servers, with three exceptions. One the operator chooses: to find a film or show in The Movie Database or TheTVDB, the server sends what identifies it (an identifier from its files, else its title and year) and never anything about who watches. One the operator chooses and each viewer turns on for their own profile, never for a child's: if the operator connects an AI hosted by someone else to help choose what to watch, the server sends it, for the titles being considered among those that viewer may see, each title's name, description, genres, length, age rating, cast, director and the other information kept for it, and that viewer's own history, list and saved filters; never another person's viewing and never a name or account. An AI the operator runs on their own servers sends nothing out. The admin area says plainly where the data goes. One a viewer chooses: a new-episode notification passes through Apple's or Google's notification service and carries no title and nothing about what they watch.

## Goals, in priority order

When two goals pull against each other, the higher one wins.

1. **Playback never surprises a viewer.** Starting, seeking, resuming, adapting to the connection and recovering from a failure just work, for every film, and what can't work is explained.
2. **Every part scales on its own,** and no single process's loss stops playback.
3. **Octave, and any client, has the server it needs,** through one documented API designed for the best viewer experience.
4. **Local disks and object storage are equals,** and what the server makes stays within the operator's budget.
5. **Deploying and operating it stay boring.**

## The API

- **One API, jellyscale's own,** versioned and published as one contract for every client, Octave first.
- **Designed from the viewer's outcome.** Every refusal and failure carries a reason a client can explain.
- **A capability is in the contract before the server serves it,** and every change to the contract reaches Octave.
- **Easy to build against.** Every operation, field and reason is described, with examples, in a reference a developer can read and try, from the running server and from the documentation site.
- **A version stays** while a supported Octave release uses it, and a client learns from the server and the documentation that a version will go at least one release before it does.
- **Octave and every client developer always have something to build against:** a working server for every change to the contract, started with one command.

## Not part of the product

- **Anything but video, ever:** music, photo libraries, audiobooks, channels and live TV.
- **Building clients other than Octave, or shaping the API around one app's screens.** Other people build their own clients; jellyscale gives them the API, its documentation and a server to build against.
- **Another server's API or features.**
- **Its own identity:** passwords, sign-up, invitations, account recovery, passkeys or second factors. Who someone is comes from the identity provider.
- **An administration screen of its own.** The admin area is part of Octave.
- **Versions made ahead by default.**
- **Plugins.**
- **More than one collection or operator in one installation.**
- **Recommendations learned from other people's viewing.** What is suggested comes from the titles themselves and from the viewer.
- **Editing titles, and uploading or deleting media, through the API.**

## The road there

Each stage is usable on its own. The product manager plans from this order.

1. **Sign in and watch.** Octave's apps sign in through the operator's identity provider, browse Films and Shows, and play any film, with subtitles and audio, one watch history and Continue watching. A TV is approved from a phone. A viewer can see their devices and sign one out. The operator sets the first everyday settings in the admin area. A deployer installs it from plain manifests or a Helm chart. Android TV and phones first.
2. **Watching from anywhere.** The picture following the connection, quick language switches, the shared upload, and playback ready before Play.
3. **Never interrupted.** Any machine can fail mid-film without the viewer losing their place.
4. **People.** New friends joining, profiles, per-viewer access, viewing hours and stream limits, devices and activity, all from the admin area.
5. **A living collection.** Notifications, disc images, filters, search, lists and collections, more like this, artwork and metadata, chapters, previews, intro skipping, teasers, new films appearing on their own.
6. **Running on Kubernetes.** Growing and shrinking with demand, upgrades without downtime, backup.
7. **Together.** Watching in step, and moving a film between devices.

Later, and second to streaming: films kept on a phone to watch offline. Apple TV is decided later. Also later, after the first launch, and optional: help choosing what to watch from an AI the operator connects, which each viewer turns on for their own profile.
