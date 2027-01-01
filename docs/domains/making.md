# Making

Everything made from a film: segments, extracted tracks, fonts and pictures; jobs, workers, capacity and the storage budget.

The video engine lives here. Its measured invariants are in [docs/engine/](../engine/README.md): read the page for the part you touch.

## Words

- **Made version:** anything the server makes from a film. All of it can be made again.
- **Job:** one run of a media tool, claimed by a worker.
- **Spec:** what identifies one made output, so that two requests for the same thing share it.
- **Segment:** a piece of a made stream.
- **Budget:** one storage budget over everything made.
- **Machine:** a worker and what it can hold.

## Must not

Know HTTP, accounts or access. Refuse a viewer: Making reports capacity, and Playback refuses.

## Rules

1. Media tools run only on workers. Making runs them, and Collection runs ffprobe to read what a file holds; both start them through `mediatool`.
2. What a spec names is the same whichever worker made it, wherever its job began and however fast it ran, so any worker can take over from any other.
3. Work is pulled. A worker takes a job only when it can hold it; overload is a queue, never a stall on one machine while others sit idle.
4. Every job has an end: its playback ending, nobody asking, or its lease. No tool outlives its lease, and a worker that lost a job stores nothing more for it.
5. One budget covers everything made. Nothing a live playback needs is removed for it, and versions made ahead go first. The 1080p copy of a 4K file is the exception: finished, it is kept as long as the file is, and never removed for room.
6. Work is ordered by who waits: a waiting viewer, then a running playback, then what is being made ready before Play, then versions made ahead, then background work. A higher class takes room from a lower one.
7. A failure is the film's only on evidence of the film itself. A failure that is the file's is remembered for that revision of the file and not retried. A re-encode that stalls three times at one place in the film, on a worker that was making other work between its stalls, while the film is made elsewhere and its input was read, is the file's failure. Any other failure, a store, a timeout or a lost worker among them, is never blamed on the file. Nothing a fault cut short or broke while it was made is stored.
8. Versions are made ahead of any viewer only when the operator chose it. Getting ready what a viewer is about to play is not that.
