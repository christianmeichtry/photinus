# photinus design notes

Two parts. Part one is the original thinking, kept because it explains why the
design looks the way it does, annotated where the code has since settled a
question. Part two is the decision log: what actually got built and the
reasoning that survived contact with the implementation. The brief and the
non-negotiable rules live in `CLAUDE.md`.

## Part one: the thinking

### What a lantern does

Each host runs one lantern process. It:

1. Checks the things it is told to check (local: disk, load, memory, systemd units,
   certificates. Remote: TCP connect, HTTP status, whatever else).
2. Probes a handful of peers, not all of them. Fan-out is a constant, not N.
3. Gossips a compact view of what it believes to every peer it talks to.
4. Merges the views it receives.

Nothing is centralized. Every lantern can answer "what is the state of the swarm" from
local memory, which means `photinus status` works from any host, including during an
outage that has taken out half the fleet.

*Settled: this is what got built. Local checks so far are disk, cpu, memory,
swap, and uptime; systemd units and certificates are still to come.*

### Membership

Probably SWIM (Scalable Weakly-consistent Infection-style Membership), or a close variant.
It is the well-trodden path here: Serf and Consul both use it, the failure detector is
sound, and the false-positive handling (indirect probes before declaring a peer suspect)
is exactly the property that makes quorum alerting meaningful.

Not inventing a membership protocol. That is a solved problem and inventing one is how
this project would die.

*Settled: `hashicorp/memberlist`, wrapped thin in `internal/swarm`.*

### State merging

Each host's status is a versioned record. Merge is last-write-wins on a per-host lamport
counter, with the host itself as the authority on its own local checks. Observations
*about* a host by other hosts are kept separately and aggregated, since that is where
quorum lives.

Open question: how much history does a lantern keep? Enough to answer "when did this
start" without a database is the goal, but that trades against memory on small VPSes.

*Settled, with one deviation: merge is newest-wins on wall-clock timestamps
rather than lamport counters, and the skew check exists precisely to guard
those clocks. The authority split became the authority rule in
`internal/quorum`. The history question is still open; today a lantern keeps
only the newest observation per subject.*

### Quorum alerting

An alert has a required agreement threshold. Default: more than half the reachable swarm.

The interesting failure case is a network partition. If the swarm splits 7/6, both halves
believe the other half is down, and both may have quorum by their own count. Options:

- Require an absolute majority of the *last known* swarm size, not the reachable one.
  A minority partition then goes quiet rather than screaming. This is the Raft instinct
  and is probably right.
- Alert on the partition itself as a distinct event, which is arguably the most useful
  thing you could tell an operator anyway.

Leaning towards both.

*Settled: the last-known-size rule is implemented and tested against the 7/6
split. Alerting on the partition itself is still open.*

*Also settled: membership was discovered (seen-alive) only, so a box that
was down when the swarm started, or when the whole fleet was restarted, was
invisible rather than shown down. `-expect <name>` now declares members
that must exist: they seed the roster at startup, count toward quorum, and
are reported down until they join. A declared member survives a graceful
farewell too. Same list on every box, like the seeds.*

### Notification

The mesh agrees that something is wrong. Now what? Someone has to actually send the email
or the webhook, and if every lantern sends it you get 14 pages for one outage.

Cheapest correct answer: deterministic election by hash. The alert has an ID. The lantern
whose node ID is closest to `hash(alert_id)` and is alive sends it. No election protocol,
no leader, and it degrades correctly when that lantern is the one that is down (next
closest takes it).

*Settled: implemented as rendezvous hashing in `internal/notify`, including
the takeover when the elected sender dies mid-outage.*

### Non-goals

- Not a metrics store. No time series, no Grafana replacement. If you want graphs of CPU
  over six months, use Prometheus. This tool answers "is it up, and does the fleet agree".
- Not agentless. The whole design depends on peers watching peers.
- Not for one server. With N=1 there is no mesh and no quorum, and you should use a cron
  job and a curl.

### Open questions from the start, and where they landed

- Transport: gRPC, or raw UDP with a hand-rolled framing? UDP is what SWIM wants.
  *Settled: memberlist's own UDP gossip with TCP fallback carries everything.*
- Language: Go is the obvious fit (Serf's memberlist is right there, static binary, good
  concurrency story). Rust if the memory footprint on small hosts matters more.
  *Settled: Go.*
- Config: file, or gossiped through the mesh itself? The second is elegant and dangerous.
  *Settled: a file. Gossiped config makes the mesh a write channel into every
  host, which is a different threat model than reading each other's health.*
- How do you bootstrap? A seed list is boring and works. mDNS for LAN is nicer.
  *Settled for now: a seed list, retried in the background, where no seed
  matters after startup. mDNS remains a nice later idea.*

## Part two: decisions made in code

### Membership is memberlist, nothing more

`internal/swarm` wraps `hashicorp/memberlist` with its default LAN config.
Joining, failure detection, and gossip transport are memberlist's job. The
wrapper adds exactly three things: an ever-seen ledger for the last-known-size
rule, a broadcast queue for flashes, and a rejoin loop. While alone, a lantern
retries the seeds every 5 seconds until the first peer connects. Once joined it
keeps re-joining the seeds, quietly, once a minute.

*The steady re-join is not busywork, it fixes a one-sided partition that does
not heal itself. A lantern behind NAT whose modem reboots drops off the wire
for a few seconds; its peers reap it, but from its own side it still sees the
whole swarm, so it never notices and never refutes (SWIM refutation needs the
node to hear the suspicion, which is exactly the traffic it missed). It sat
online and reported down until a human restarted it. A Join is a push/pull to
the fixed seed list, so a periodic one puts a reaped-but-online box back on its
own within the minute, without scaling fan-out. Seeds keep mattering for the
life of the process; that is what keeps rule 1 honest, not their going away.*

### Last known swarm size is an ever-seen ledger

Quorum is a majority of the last known swarm size, not of the currently
reachable members. The current implementation of "last known" is the set of
lantern names ever seen alive, including self, and it never shrinks. A crashed
lantern still counts toward the denominator, which is what makes a minority
partition go quiet.

Consciously deferred: shrinking the ledger on *graceful* leave. Until that
lands, decommissioning a lantern permanently inflates the denominator and a
swarm that shrinks a lot will refuse to alert. This is the safe failure
direction (quiet, not screaming), but it needs fixing before real use. Also
deferred: alerting on the partition itself.

### Flashes carry only the sender's own observations

A flash is a JSON array of the sender's own observations, queued on
memberlist's TransmitLimitedQueue. memberlist re-gossips each message to a
constant sample of peers per round, so propagation is swarm-wide while fan-out
stays constant (rule 3). Lanterns do not re-encode or forward what they merged
from others; the transport already does that, and forwarding merged state
would blur rule 4's line between own facts and aggregated hearsay.

On receive, the newest observation per (observer, check, target) wins.
Observations claiming to come from the receiving lantern are dropped: a
lantern is the sole authority on its own checks and no peer may overwrite
that, accidentally or otherwise.

Consciously deferred: a compact binary encoding. JSON is fine for a handful of
checks; it will not be fine for hundreds, since flashes ride in UDP gossip
packets of roughly 1400 bytes. Also deferred: full state sync on join via
memberlist's push/pull hooks (LocalState/MergeRemoteState are stubs). A late
joiner converges within one flash interval anyway, since flashes repeat.

### Remote swarms: advertise and the shared key

Two flags make multi-machine swarms workable. `-advertise host[:port]` tells
peers where to reach a lantern when the bind address is not what the world
sees (NAT, several interfaces); without it memberlist guesses, which is right
on simple LAN boxes and wrong almost everywhere else. `-key` is a shared
swarm secret: it switches on memberlist's gossip encryption and doubles as
the join gate, since a lantern without the key cannot decrypt anything and
is refused. The cipher key is derived from the passphrase with SHA-256, so
operators pick a sentence instead of minting exactly 32 bytes. The key also
reads from `$PHOTINUS_KEY` so it does not have to sit in `ps` output.

Consciously deferred: per-lantern identity or certificates. One shared key
means one trust zone, which matches the current design assumption that the
swarm runs on a network you already trust with your monitoring. Also still
using memberlist's LAN timing profile; geographically spread swarms over
WAN links will want the WAN profile once that becomes real.

### Status is a unix socket, answered from memory

`photinus status` talks to the local lantern over a unix socket
(`photinus-<id>.sock` in the temp dir by default) and the lantern answers
entirely from its in-memory store (rule 2). Nothing in the status path opens a
network connection. The same handler is the natural seed of the future
read-only HTTP status API that the mobile app will use; when that lands it
must remain something any lantern can serve.

### Observations age out

An observation older than five flash intervals stops counting toward quorum.
A dead lantern's last opinion therefore fades instead of voting forever. The
age cut lives in `quorum.Decide` and is applied at decision time, not at
merge time, so the store stays a plain newest-wins map.

### The authority rule: local checks do not need quorum

Only one lantern can see its own disk, so a local check could never reach a
majority. Rule 4 already contains the answer: a lantern is the sole authority
on its own local checks. In code, local checks set their observation's target
to the lantern's own ID, and `quorum.Decide` treats an observation whose
observer equals its target as authoritative: it decides alone, needs no
agreement, and hearsay about the same subject never mixes with it. If the
authority's observation goes stale (the host died with its lantern), the
subject falls back to ordinary quorum, which in practice means the tcp checks
and membership take over the story of that host.

### Resource checks and what they measure

`uptime`, `disk`, `cpu`, `memory`, and `swap` are threshold checks on the
current value, per the non-goal of never storing history. Platform probes
live behind build tags; on platforms without a probe (currently Windows,
which is on the roadmap) they report "not applicable" and never fail.

- Linux reads `/proc`: uptime, meminfo for memory and swap, and cpu
  utilization as the delta of `/proc/stat` ticks between flashes, which is
  real utilization averaged over one interval.
- macOS reads sysctls. Memory leans on `kern.memorystatus_level`, the
  kernel's own estimate of available memory in percent; counting free pages
  would read a healthy Mac as nearly full, because file cache is kept hot on
  purpose. CPU has no tick counters in sysctl, so the probe approximates
  utilization as the one minute load average spread over the cores; it
  overcounts when processes wait on disk and undercounts short bursts, both
  fine for a threshold check. Swap parses `vm.swapusage` and remembers that
  macOS resizes swap dynamically.
- A host with no swap configured reports OK, not "not applicable": nothing
  can fill up, which is the healthy answer.

### Skew, the relational check

Skew measures clock drift between lanterns from the timestamps flashes
already carry, and it is the reason the check lives in `internal/lantern`
rather than `internal/check`: it produces one observation per peer and needs
the received flashes to do it. A flash stamped S arriving at local time A
gives A minus S, which is the true offset plus transit delay. Delay is always
positive, so the minimum over a sliding window of fresh flashes approaches
the true offset; re-gossiped old flashes are filtered out by only sampling
stamps newer than anything heard from that peer before.

The aggregation does the diagnosis without any extra machinery. A peer with
a wrong clock is observed skewed by every lantern and quorum convicts it. A
lantern whose own clock is wrong accuses everyone, convinces nobody, and is
itself convicted by the rest of the swarm. Skew also matters for a selfish
reason: observation aging compares peer stamps against the local clock, so a
lantern drifted beyond maxAge silently loses its vote. The default threshold
of 5 seconds sits inside the default aging window of 10 seconds.

### Warnings are not outages

A disk at 91% has not taken anything down: the host is up and its lantern is
the one reporting. Calling that DOWN would train operators to ignore DOWN.
So subjects have three states. Resource checks and skew can only reach WARN;
DOWN is reserved for reachability checks confirmed by quorum. The status
table sorts DOWN above WARN above up, and notifications carry the split as
kinds: down, warning, recovered (up after down), cleared (up after warning).
An escalation from warning to down notifies again; the way back down the
ladder notifies as what it now is. Colors in the status output are
decoration, never information: everything they say is also in the words, so
pipes and NO_COLOR lose nothing.

### The lantern check: membership becomes a subject

Membership always knew who stopped answering; it just never told quorum.
The lantern check closes that loop: every flash, each lantern reports every
known peer (the ever-seen roster minus itself) as up or down according to
its own membership view, as ordinary aggregated observations under the
check name "lantern". A dead host is then convicted by quorum and paged
like anything else, with no configuration. Nobody reports on themselves, so
the subject can never be authoritative: a partition's minority can see the
majority as dead all it wants, it will never reach quorum about it.

This is also why the standard local checks now run by default: one binary
plus a seed equals a monitored host, which is the installation story the
brief promised. `-watch` adds or overrides, `-defaults=false` opts out.

### Flashes split before the packet does

With defaults, skew, and liveness, a five-host swarm puts around fourteen
observations in a flash, and the JSON outgrows the roughly 1400 byte UDP
gossip packet. A broadcast that does not fit never leaves memberlist's
queue, and the failure mode is silence. So a flash is chunked: observations
are packed greedily into payloads capped at 1000 bytes and each chunk
gossips independently. Merging is per observation and does not care how
they arrive. The binary encoding stays on the roadmap; chunking makes the
current encoding safe rather than efficient.

### Website checks: http and cert

Both are remote checks like tcp, so quorum, notification, and status
needed nothing new. The verdict mapping is deliberately strict for http:
2xx and 3xx are up and everything else is down, including 4xx, because
the operator watches a URL expecting it to work, and a 404 on that URL is
a broken thing regardless of how alive the server process is. TLS
verification stays on for the same reason: a certificate browsers reject
means users cannot reach the site, and the check must not be more
forgiving than the users are.

The cert check is where warn against down earns its keep: broken,
mis-hosted, or expired certificates are outages (browsers block on the
spot), while a certificate inside the warning window (7 days by default,
per-check overridable) warns days before the outage would happen. The
expiry judgment is a pure function over the leaf certificate so the
clock-dependent logic is table-tested without a network.

### HTTP on the gossip port: one open port, every door

A phone app should need one address and nothing else: no second port to
open, no DNS, no reverse proxy. So the status HTTP shares the port gossip
already uses. memberlist's TCP stream messages begin with a binary message
type in the low teens; an HTTP request begins with an ASCII method letter.
One peeked byte tells them apart, so the lantern wraps memberlist's TCP
transport, sniffs each accepted connection, and routes gossip to memberlist
and HTTP to the status handler. UDP is untouched. The peeked byte is always
replayed, so memberlist's streams are byte-identical to before; a short
read deadline keeps a silent connection from wedging the accept loop.

This makes rule 2 true for clients, not just for `status`: the status JSON
carries every member's advertised `host:port` (the swarm already tracks
these, NAT remaps and custom ports included), so an app handed one
lantern's address learns every other door from the first reply and fails
over directly when its favorite goes dark. A single configured address is
never a single point of failure.

The HTTP surface only exists when a `-panel-token` is set: the data is
bearer-guarded (constant-time compare), the shell and icons stay open so a
browser can load then prompt for the token, and CORS is permissive so one
door can be queried cross-origin by a client holding the token. The gossip
port answering HTTP means a scanner gets a 401 instead of a dropped
connection, which is acceptable: read-only, token-gated, and the gossip
side is still protected by the swarm key. The token crosses in plaintext
for now; the fast-follow is self-signed TLS on the same mux (a TLS
ClientHello is also first-byte distinguishable, byte 0x16) with the app
pinning the certificate.

### The web panel: a dashboard with no dashboard host

`-panel addr` makes a lantern serve a read-only HTML panel plus
`/status.json`, both answered from local memory like everything else.
The point is what it is not: there is no dashboard host, because every
lantern serves the same panel about the same swarm, so pointing a browser
(or DNS round-robin) at any box works and any box can die. The page is a
single embedded file with no external dependencies, state words carry the
information and color only decorates, and it is unauthenticated by design:
loopback-bound by default in the fleet script, and anything public
belongs behind a reverse proxy with auth. This is also the read API the
future mobile app rides.

### Checks pace themselves

Every check ran every flash until the first fleet measured what that
means: a TLS handshake against every watched website from every box
every two seconds. Checks now declare a cadence (http and tcp five
minutes, cert hourly, local resource checks every flash), and a paced
verdict keeps riding each flash with a TTL that outlives the gap, so
quorum never mistakes slow for stale and late joiners hear everything
at once. Stores prune what is long past voting.

### Farewell: leaving on purpose shrinks the swarm

The ever-seen ledger never forgot, so a decommissioned lantern inflated
the quorum denominator forever. Now a shutting-down lantern says
farewell in the flash envelope (additive since wire v1), and receivers
forget it entirely: roster seat, its word, everything said about it.
Only the graceful earn this; the merely dead stay counted, which is
what keeps a minority partition quiet. memberlist's own left-state was
not distinguishable at the receiving callback, so photinus says it in
its own wire instead.

### Flap damping: one page says bouncing

A subject that changes state four times inside ten minutes is flapping.
The tracker sends one flapping notification, suppresses the bounce
pages while it continues, and closes with one settled page after five
minutes of held state. Status always shows the live truth; only the
pager is spared. A real outage after settling pages normally.

### Notification: hash election, no protocol

Every lantern detects the same outages, so the problem is not sending a page
but sending exactly one. The election is rendezvous hashing: each alive
lantern gets a score from hashing its ID with the alert, the highest score
wins, and everyone computes the same winner from the same facts. There is no
election protocol, no term counters, no coordinator, nothing to time out.
When the winner is dead it is simply absent from the alive list and the next
score wins by the same arithmetic.

The tracker on each lantern fires only on state transitions: down when a
subject newly reaches quorum, recovered when it stops. Three edges got
explicit treatment:

- **Startup.** A lantern that just started is a swarm of one and its own
  vote is a quorum, so the tracker stays quiet for a warmup equal to the
  observation aging window. After warmup, an already-down subject does page:
  a fresh swarm facing a dead host should say so, and a restarted lantern
  occasionally re-paging an ongoing outage is the right side of that trade.
- **Unknown is not recovered.** A subject with zero live observations keeps
  its last known state and produces nothing. Stale is silence, not good
  news.
- **The elected sender dies mid-outage.** Survivors cannot know whether the
  page got out before the death, so the next winner sends it again. A
  duplicate page beats a silent outage, deliberately. Membership growth
  alone never re-pages; only the recorded sender's death does.

The outbound channel is one exec'd command with four arguments: kind, check,
target, and a sentence. No retry: a notification channel that needs retries
needs fixing. More channels (mail, webhooks) can come as more Senders, and a
second channel is explicitly not wanted until one alert reliably arrives
exactly once.

That bar was met, so a second Sender exists: `-notify-url` (with
`-notify-url-token`, default `$PHOTINUS_NOTIFY_TOKEN`) makes the elected
lantern POST the page itself, body plus ntfy-style title, priority, and tag
headers that any webhook receiver can read. Built-in delivery earned its
place because the exec channel quietly reintroduced a fleet-wide
dependency: the elected sender is any lantern, so the pager script had to
exist on every box, and a missing `/tmp` script on the one winner meant a
silent outage. Now the flag is the whole setup, and `-notify` still runs
alongside for operators who want their own transport. Election and damping
are untouched: only the last hop is new.

Under a partition both sides still make independent decisions, but the
minority cannot reach quorum at all (the last-known-size rule), so it also
cannot page. Exactly-once is therefore per connected majority, which is the
strongest claim a coordinator-free design can honestly make.

## Verified behavior

Two lanterns on one machine, seeded at each other, both watching a TCP port
with nothing listening:

- both see the swarm as 2 lit,
- both independently report the target DOWN with 2/2 agreement,
- killing one lantern with SIGKILL leaves the other answering status
  instantly from local memory,
- after the dead lantern's observations age out, the survivor's single vote
  cannot reach a quorum of 2 and the alert clears: a minority goes quiet.

Three lanterns with `-notify` watching the same dead port:

- exactly one page fires, from the lantern every log independently names as
  the winner,
- bringing the port up produces exactly one recovered page,
- killing the elected sender mid-outage produces exactly one takeover page
  from the next winner.

Encrypted swarms: two lanterns sharing a key form a swarm; a third with the
wrong key is refused with a plain reason in its log.

## Open problems, in rough order of next

1. The YAML config file and per-OS default paths; the flag list has grown
   past what a systemd unit should carry inline.
2. Graceful-leave shrinking of the ever-seen ledger, and alerting on
   partition (the two halves of the partition problem in CLAUDE.md).
3. Windows probes for the resource checks.
4. Binary flash encoding once observation counts grow. Skew and the resource
   checks added observations per lantern, so this is closer than it was.
5. More notification channels as additional Senders; the webhook poster
   (`-notify-url`) landed, mail next.
6. How much history a lantern keeps, so status can answer "when did this
   start" without becoming a database.

## The net check (0.0.9)

Network rate joined the default local checks. It measures the byte counters
of the default-route interface between flashes, the same delta pattern as
the cpu probe, and reports "net is X in, Y out on eth0" as an authority
observation. There is deliberately no default threshold: nobody knows a
universal number for "too much traffic", but an operator glancing at the
panel knows their own boxes' normal at a glance, and that is what the check
is for, spotting the box that suddenly moves ten times its usual. A
`-watch net:200` names a combined Mbit/s limit and makes it warn. Linux
reads /proc/net/dev, macOS asks the bundled route and netstat tools,
Windows reports not applicable until its probe lands.

The panel's mesh also stopped darting in this release: lanterns hold fixed
constellation spots and entrain their flash phase into unison, which is
the behavior the project is named for, and the gossip threads between them
are bowed instead of straight.

## The gate (0.0.10)

A night of fleet work produced two process failures worth more than the
bugs they let through. A shell pipeline laundered go test's exit status
through tail, so a red run pushed anyway; and the dev Mac, deep in swap
with a 92 percent full disk, stalled random test binaries for minutes,
which read as deadlocks in packages that contain pure functions. Both
have the same cure: production rolls only from a commit the gate action
calls green, on clean runners. The gate is .github/workflows/gate.yml
(gofmt, vet, race tests in series, panel and worker script parsing, and
a cross-compile of every fleet platform), mirrored locally by
scripts/preflight.sh. The relight procedure lives in scripts/relight.sh
now too: it earned its scars (a pgrep that matched its own nohup wrapper
and killed the wrapper instead of the lantern) and belongs under review
like everything else.

## The pulse check: a dead man's switch

The most requested pattern in self-hosted monitoring is the inverted
check: a backup cron that must run nightly cannot be probed, it has to
report in, and the alarm condition is that it stopped. healthchecks.io
made this a product; in a mesh it falls out almost for free, and with no
single point of failure, because the ping may land on any lantern.

The pieces. `-watch pulse:backup-db:26h` declares the pulse, the same
declaration on every box like -expect and seeds. The job pings
`/pulse/backup-db` on whichever lantern is handy, guarded by the same
bearer token as the status data. The receiving lantern stores the ping as
its own up observation, so it rides the next flash like anything else,
and every lantern remembers the newest ping time it has heard for each
name, separately from the observation, so the baseline survives after the
receipt itself ages out.

Silence must produce votes, not mere absence. An absent observation is
unknown, and unknown never alarms; only an explicit down can, which is
the same principle behind the versioned envelope dropping what it does
not understand. So every lantern that declares the pulse checks the
newest known ping time against the window on every flash, and past the
window it emits its own down observation. That is one opinion per
lantern, and quorum turns the opinions into the one page. A single box
with a wrong clock sees silence where there is none, convinces nobody,
and stays a minority of one, exactly the skew story again.

Rule 4 deliberately does not apply: the target is a job name, not a
lantern id, so no observer is the authority on it and normal quorum runs.
The baseline for a never-pinged pulse is the lantern's own start time,
so a fresh boot waits out one full window before complaining, and a name
can be pinged before it is declared: the receipt still records and
gossips, the reply just says so, and evaluation begins where and when the
declaration lands.

## The bug run (0.0.15)

A planned hunt, executed in full. Four P0 findings, each pinned by a
test before its fix: observations too large for a gossip packet were
queued into oblivion by memberlist's queue (never sent, never pruned);
gracefully departed lanterns could resurrect as ghost votes through
push/pull anti-entropy on any peer that missed the farewell (bounded
tombstones now refuse pre-departure observations); warn votes could
launder a single down opinion into a swarm-confirmed outage (DOWN now
needs a quorum of downs); and pulse names are bounded at the flag and
the door, never the lantern's own name. P1 hardening: a TTL floor so a
stalled lantern's authority rows do not blank fleet-wide, tracker and
pulse maps that forget vanished subjects, an escaped regex in the
panel's detail trimming. The gate grew an analyze job (staticcheck,
govulncheck, both clean) and three fuzz targets that ran 8.5 million
executions without a crash. A five-lantern soak at 200ms flashes under
random pauses and kills ended five lit, no stale subjects, and one
correct DOWN: the soak's own pulse, whose pinger had exited with the
churn. Push/pull sync measured at 118 KiB for 600 observations.
## The config file (config-file branch)

The deployment story lands: one YAML file per box, at the per-OS default
path or wherever -config points, covering everything the flags do.
Precedence from strongest: a flag given on the command line, then the
file, then a flag's environment default. Lists (seeds, expect, watch)
replace rather than merge, so what runs is always readable from one
place. Parsing is strict, an unknown key is an error: a config file that
silently ignores a typo monitors less than the operator believes, and
that is the worst failure mode a monitoring tool has. yaml.v3 is the one
new dependency; YAML is the format this project committed to in its
brief, and hand-rolling a YAML parser is how projects die. The research
behind doing this now: config-as-code is the loudest theme in what
self-hosters ask of monitoring tools, it is most of why Gatus is loved
and one of the top requests Uptime Kuma cannot serve.

## The cpu check measures load, not ticks (0.0.17)

drongar paged 24 cpu warnings in a day, one of them cleared a second
after it fired, while the box sat at load 0.6 on 4 cores, 55 days up.
The old probe compared two-second /proc/stat deltas against the
threshold, so any cron burst that pinned the cores for one sampling
window read as an emergency. The check now reports the one minute load
average spread over the cores on every platform, which macOS already
did: the kernel's own damped mean, free to a tool that stores no
history, measuring queued demand rather than momentary use. Linux load
counts uninterruptible disk wait too, which is kept on purpose, an
IO-starved box deserves the warning, and the detail sentence says load
so the words stay honest. Uncapped: load past the core count is the
signal.


## The alert delay (PR: down hold-down)

A ten second gossip blip on a home NAT paged a box down and recovered
ten seconds later, for nothing anyone could act on. A page must warn of
what happened or is coming, not what might maybe eventually be a problem.
So a down now waits out an alert-delay before its first page: brief
outages under it are still logged by the tracker and shown live on the
panel, but never pushed, and a subject back before the delay elapses
pages nobody. It guards every check, not just the twitchy lantern
liveness one, because the operator who sets a delay means it for alarms
in general. The default is two minutes; -alert-delay 0 restores instant
paging for anyone who wants it. Recovery and warnings are never delayed,
and a subject that flaps faster than the delay never commits a down, so
chronic sub-delay bouncing is logged but not paged, which is the same
trade the delay makes on purpose.


## Hysteresis on resource thresholds (0.0.19)

The N=40 experiment put drongar's load average exactly on its threshold
and the check narrated every ripple: fifteen pushes about one unchanged
fact. Resource checks now carry a hysteresis band: warn above the
threshold, clear only ten points below it (net uses 85 percent of its
Mbit limit). A box riding its line says so once and stays warned, which
is the truth, and says cleared once, when it genuinely recedes. Uptime
is exempt: it clears by time passing, not by a value receding.


## Rename: swarm secret and swarm token (0.0.20)

The two secrets got clearer names and the old ones were dropped outright,
no aliases, since the fleet is still small enough to break. The gossip
secret is the swarm secret (-swarm-secret, $PHOTINUS_SWARM_SECRET,
swarm_secret): symmetric, server only, whoever holds it is a member. The
read credential is the swarm token (-swarm-token, $PHOTINUS_SWARM_TOKEN,
swarm_token): it guards status reads and lives on phones and browsers.
Secret and token, not key and panel-token: one is the thing you guard,
the other the thing you hand out, and both belong to the swarm.

## Alert tiers and the critical mark (0.1.4)

A step back settled what photinus is for its operator: an always-on ambient
dashboard first, a desktop investigation tool second, a pager last. The panel
on a screen you glance at all day IS the medium-urgency channel; a push has to
be earned, because a push that can be ignored teaches the operator to ignore
pushes. That collapses alerting into three tiers:

- silence: blips shorter than the alert delay, and warnings on subjects
  nobody marked. The panel still shows them live.
- the panel: everything. Warnings live here on purpose, certs included: an
  expiring cert warns for days on a screen the operator already looks at.
- push: a critical subject that goes down, comes back, or starts flapping.
  Nothing else. Warnings never push, no matter the subject.

The operator marks a watch critical in the spec itself, CLI and YAML alike:
`-watch critical:http:https://client.example`. The prefix survives the same
string all the way from config to parser, so the YAML needs no second field.
Lantern liveness is critical without marking: a lantern going dark means
monitoring coverage is degraded, and that outranks whatever the box watched.
Local resource checks and skew can only warn, so they never push at all; the
box that pages you is the one whose lantern died, which the membership check
already covers.

Enforcement lives in the delivery layer, not the tracker. Election, damping,
and the alert delay do not care how a page travels; two Sender wrappers do
the policy work. Critical() stamps each event from the marked set, and
PushOnly() wraps the phone-reaching channels (-notify-url, APNs), passing
only critical down/recovered/flapping/settled. The exec command is a paper
trail and hears everything, with "critical" or "routine" appended as a fifth
argument, the contract growing at the end as it must. Criticality is config,
not gossip: like seeds and -expect, the same markers belong on every box,
because any lantern can win the election and it pages by its own config.

The sharp edge to know: a fleet that pages today and rolls onto 0.1.4
without adding critical: markers stops paging for watched services (lantern
deaths still page). The startup log says so out loud whenever push channels
are configured, counting the marked watches, or warning that none are.

status.json carries `critical` per subject (additive) so the panel and the
app can weight a critical outage differently on the ambient screen.

## Down re-probes fast (0.1.5)

The bake-off against UptimeRobot caught a class of false page the mesh was
supposed to kill, and the cause was architectural, not vantage. photinus.dev
lives on shared hosting that brownouts for a couple of minutes at a time:
TLS still answers, the HTTP response takes longer than the check's timeout.
Three lanterns' probe windows landed inside one brownout, quorum was real,
and the operator got a down page and a recovered page for a site that was
fine minutes later, three times in fifteen hours.

The alert delay was built to eat exactly this: a subject back up before the
delay expires never pages. But the delay can only filter a blip if fresh
evidence arrives inside its window, and http paces at five minutes, so one
timed-out probe stood unchallenged past the two-minute delay every time.
The delay delayed; it filtered nothing.

So a paced check that just said down re-probes every thirty seconds until
it says up again. A brownout now clears well inside the delay and never
pages, the panel shows reality within thirty seconds instead of five
minutes, and recovery after a real outage shows fast too. Warnings keep
their slow pace on purpose: a cert that expires in eight days will not
change its mind in thirty seconds, and re-probing it fast would only load
the very host being watched. Thirty seconds is deliberate: fast enough for
four fresh looks inside the default delay, slow enough not to hammer a
server that is already struggling.

## The push relay (0.1.6)

The .p8 signing key is team-scoped: whoever holds it can push to every app
under the team. That was tolerable while every box was the operator's own;
it stopped being tolerable the day a client's production box joined the
swarm, and it was never going to survive photinus going public, where
strangers' lanterns must page phones without ever seeing a key.

So: photinus-relay, a second binary from the same repo (cmd/relay). It is
deliberately almost nothing. One endpoint, POST /relay, accepting exactly
one shape: a single alert (token, env, title, body, an optional collapse id
and kind) for a single device. The relay validates, signs with the key only
it holds, forwards to Apple, and mirrors Apple's verdict back. GET /healthz
says it is alive. There are no accounts, no storage, no state but an
in-memory rate window; nothing to breach except the key it exists to guard,
and abuse is answered with per-IP and per-token rate limits, a two-kilobyte
request cap, and the refusal to forward anything that is not an alert.

The lantern side is -push-relay url,url: the elected lantern walks the list
and delivers through the first relay that answers, the same failover idiom
as the app walking its doors. It is exclusive with the -apns flags, one box
pages one way. The relay reuses the direct sender's signing and wire code
(one seam, doPush), so there is exactly one implementation of talking to
Apple. Registrations still ride the gossip; the relay never learns who is
registered, it sees one token per push and forgets it.

The relay runs on loopback behind each host box's existing reverse proxy,
which owns TLS; two boxes on unrelated providers give the client-side
failover something to fail over to. Deliberately out of scope for now:
end-to-end payload encryption (phase 2, with the app's Notification Service
Extension) and any relay-side identity. When photinus is public, the relay
is what ships in the default config, and the -apns flags become the
self-hosting option.

## Facts versus opinions in the store (0.1.7, 0.1.8)

Two live incidents, minutes apart, drew the same lesson from different
directions: the store holds two kinds of observation and they age
differently.

An opinion is a lantern's current view of a check it runs. Opinions are
cheap to replace: the next probe regenerates them, so they may die with
their observer. When a lantern says farewell, every peer forgets its
opinions and a tombstone keeps anti-entropy from resurrecting them; when a
paced check recovers, its next probe is a cadence away. 0.1.7 fixed the
TTL half of this: the observation that carries a down check back up used
to inherit the shrunk re-probe TTL and expired long before the next
scheduled probe, leaving the subject voterless ("no fresh word") for the
rest of its hour.

A pulse receipt is a fact: the job pinged at time T. No probe can
regenerate it, the job will not ping again until its next run, and the
whole point of a dead man's switch is remembering exactly when the last
ping happened. 0.1.8 made receipts survive everything an opinion does not:
forget() spares them, departure tombstones let them merge back, and a
restarted lantern may take its own receipt back from the swarm, the one
case where hearing your own word from a peer is not spoofing but the
swarm handing back what only it still remembers. The measure, as always:
the fact "the job pinged at T" must stay true when any single node
disappears, including the node that heard the ping.

## Reaping the never-declared dead (0.1.10)

An APNs stress test left a phantom: an ephemeral lantern joined the real
swarm, failed, and quorum correctly called it down. It then never cleared.
The roster (everSeen, the quorum denominator and the liveness subject list)
keeps a merely-dead member forever, and only a graceful Leave removes one.
That rule is deliberate and load-bearing: a lantern that stopped answering
stays counted so a minority partition can never reach quorum about the
majority, and a declared -expect box shows down until the operator removes
the declaration. But a node that was never declared and never returns has
none of those reasons to persist, and it lingered as a DARK card with no
way to age out.

So a never-declared member that stays dead past a long grace (one hour) is
reaped from the roster. The grace is the whole subtlety: shorter than a
partition's heal time, forgetting the far side would let a minority reach
quorum, so the window is set well past any partition expected to auto-heal.
Declared members are exempt entirely, which is why the operator's real fleet
(all in -expect) is unaffected: only transient, test, or decommissioned
nodes that were never declared get forgotten, and a reaped node that returns
simply rejoins. Reaping is silent: the subject goes to no-voters, which is
unknown, which never pages, and the stale down observations age out on their
own once no lantern reports the subject any longer.

The immediate lesson was operational, recorded with the fix: never join the
real swarm with a throwaway id to test push; read the gossip without
joining, or stand up a separate swarm on another port and key.

## Retiring a subject: photinus forget (0.1.11)

Removing a watch used to leave a ghost. Each lantern that watched a site
gossips observations about it with a TTL long enough to ride between
probes: five hours for a cert, paced hourly. Drop the watch on every box and
no lantern generates the subject any more, but the last observations linger
their whole TTL, re-shared by anti-entropy the entire time, so a retired
cert watch shows up on the wall for five hours. The reaper (0.1.10) solved
this for a dead lantern's own subject; a removed watch has no lantern to
reap.

So `photinus forget <check> <target>` retires a subject the way Farewell
retires a lantern: the local lantern drops its observations, tombstones the
subject so anti-entropy cannot hand it back, and broadcasts a forget
envelope (additive wire field) so every peer does the same. The tombstone
refuses any observation stamped before the forget and expires after
seventy-two hours; a fresh observation, stamped after, means the operator
re-added the watch, so it passes and clears the tombstone. Forgetting a
subject a box still watches is therefore harmless: it reappears on the next
probe, freshly stamped. The command rides the local unix socket, never a
network door, because erasing a watch is the operator's business and no one
else's. One command retires a curated-away watch or a decommissioned box
without waiting out any TTL.

## A flash supersedes its predecessor in the gossip queue (0.1.12)

Found on the real fleet after two weeks of burn-in. Two lanterns, drongar
and ewok, had grown to 2.4 and 5.5 gigabytes of memory and were burning
more than half a core each; drongar had pushed its host into swap
exhaustion, and both were missing memberlist's UDP probe deadlines, which
read from outside as a network problem. The network was fine. The queue
was not.

Every flash chunk was queued as a broadcast that nothing ever superseded:
memberlist keeps such a payload until it has been transmitted its
retransmit-count times, and the queue itself has no size cap. Enqueue rate
scales with the watch list (each flash carries the whole view, chunked to
packet size, every interval); drain rate is fixed by gossip cadence and
packet budget. The 2026-07-24 roll added eighteen watches and pushed the
enqueue rate past what the two slowest boxes could drain, and from that
hour their queues only grew. The failure compounds twice over: memberlist
walks the whole queue on every unnamed enqueue looking for broadcasts to
invalidate, so a million-deep queue also costs most of a core, and a
starved process misses probe deadlines, which makes peers look flaky,
which is the one thing a monitor must never fabricate. The three healthy
boxes sat just under the same cliff.

The fix is that a flash chunk now carries a name, its chunk index, and
memberlist replaces a queued broadcast when a new one arrives under the
same name. This is correct because a flash is a snapshot: every flash
restates the lantern's entire view, so a queued older chunk holds nothing
the newer one does not carry, and retransmitting it would only crowd out
fresh news. The push-registration envelope follows the same rule. One-off
payloads, farewells and forgets, stay unnamed and are never superseded:
they are said once and must be heard. The queue on a healthy lantern now
holds at most one flash's worth of chunks, and a lantern whose queue still
backs up says so in a log line instead of quietly eating its host.

## Blackout: many services at one address going dark together (0.1.13)

Earned on 2026-08-31. A graceful reload wedged apache on one host and took
every vhost with it for close to eight hours. photinus saw all of it: every
watched site was convicted down within a minute and sat red on the panel
the whole morning. Not one page went out, and the tier policy was right to
withhold them, because each of those sites was marked routine and a routine
site having a bad morning is exactly what the operator asked not to be
woken for.

The hole is not in the policy but in what the policy is allowed to see. A
tier answers "does this subject deserve a page", one subject at a time, and
that is the right question for one subject. It is the wrong question for a
machine. Nine routine sites are nine small matters; nine routine sites on
one host all falling silent in the same minute is one large one, and no
subject carries that fact, because the fact is about the group. So the
lantern reads it off the group: when every watched service at one address
is down, that is a **blackout**, and a blackout pages whatever tier its
members carry.

**Where the grouping comes from.** Each check already dials its target, so
it already knows which machine answered; it now reports that address
alongside its verdict and the lantern remembers it per subject. Nothing is
declared, nothing is configured, and nothing has to be kept in step with
reality: move a site to another host and the grouping follows on the next
successful probe. The address is remembered from the last probe that got
far enough to learn it, which is what makes the rule work at all, since at
the moment a machine goes dark nothing can be resolved from it any more.

**Nothing new rides the wire.** Every lantern already holds the swarm's
verdicts and its own address book, which is all the rule reads, so a
blackout is derived from local memory (rule 2) and the wire format is
untouched. The blackout becomes a synthetic subject, `blackout <address>`,
handed to the notification tracker with the others, so it inherits the
alert delay, the flap damping, the hash election and the recovery notice
without a line of new notification code. Two lanterns with genuinely
different DNS answers would group differently and could each page; that
costs a duplicate in a rare case, which beats inventing a second agreement
protocol to prevent it.

**The rule is deliberately strict**, because it pages: every watched
subject at the address must be down, there must be at least three of them
(`-blackout`, `-1` switches it off), and they must span at least two
distinct sites, since two subjects are usually the http and the cert of one
site and one site is not a machine. A partly broken host still has
something answering, and that is the per-subject case the tiers already
handle correctly. A subject nobody has a live word on blocks the call
rather than helping it: silence is not evidence of darkness.

What this replaces is the canary, the workaround of marking one site on a
host critical so that the host's death has a voice. The canary also pages
for its own troubles, which is a page the operator did not want; the
blackout rule pages for the machine only.

## Tuning the flash interval for larger fleets

`-interval` (default 2s) is the cadence a lantern flashes and runs its cheap
local checks; a YAML `interval:` key sets the same. Total swarm gossip and
per-lantern check load scale roughly as one over the interval, so a large
fleet, or one on Pi-class hardware, can raise it to 5s and cut both by about
two and a half times. What does not change: memberlist's own failure
detection, which is how a dead lantern is noticed, runs on its own timers
regardless; and the alert delay dominates time-to-page anyway, so a slower
interval adds only a second or two there.

Two things to know before turning the knob. Everything derived from the
interval scales with it, and the one that matters for an always-on screen is
the panel's liveness signal: the flatline and per-lantern quiet thresholds
are four and ten flashes (`interval_ms` carries the cadence to the panel and
app so they stay correct at any value), so at 5s a wedged door reads as
stale in twenty seconds instead of eight. And it must be uniform: the panel
derives its thresholds from whichever door it queried, so a fleet running a
mix of intervals gives ambiguous staleness. Set the same value on every box,
or leave it at 2s, which is right until the fleet is large enough that the
gossip actually costs something.

## Skew measures the send time, not what the flash contains (0.1.14)

The skew check estimates a peer's clock offset as arrival minus stamp,
taking the minimum over a window so that transit delay, which is always
positive, falls out. That is sound, but until 0.1.14 the "stamp" was taken
from the observations inside the flash rather than from the flash itself,
and those are two different moments. An observation's timestamp is when the
thing was *seen*: a paced http check carries a verdict up to five minutes
old, and a pulse receipt deliberately carries the moment an external job
pinged, which can be days back.

A per-observer high-water mark was supposed to keep old news out ("a flash
stamped later than anything heard from this observer is a fresh sample").
It does, until a lantern says farewell: the farewell path clears what is
known about the departed peer, high-water mark included, while deliberately
keeping its pulse receipts, because a receipt is a fact that must outlive
its receiver. So the first word heard back from a returning lantern could be
a receipt from last Monday, and with nothing to compare it against it opened
the measurement window.

That is not hypothetical. Relighting ewok during a routine roll made the
swarm agree that ewok's clock was 33h16m behind, which was exactly the age
of its weekly cert-renewal receipt. A smaller instance of the same thing had
been sitting in the notify log for a month reading "about 5m33.7s behind",
which was the age of a paced check. The clocks were in step the whole time.

The fix is to stop inferring the send time. The flash envelope carries
`from` and `sent`, additive within wire v1, and a clock sample is taken once
per received envelope from those two fields and nowhere else. The
per-observation path and its high-water mark are gone, along with the state
they needed.

A lantern too old to send `sent` is left **unmeasured** rather than guessed
at: it simply stops appearing in skew verdicts until it is upgraded. That is
the wire policy applied to a measurement, and during a rolling upgrade it
means partial skew coverage for as long as the roll takes. The alternative,
falling back to the newest observation in the envelope, would have kept
coverage at the price of occasionally reporting a healthy clock as adrift,
which is the failure this whole section is about.

Two smaller things fall out of it. A lantern no longer measures itself:
before the fix a restarted lantern took its own receipt back from the swarm
and reported *its own* clock as hours adrift, which is how the incident
first showed up on the panel. And chunking now measures the envelope instead
of assuming sixteen bytes for it, since `from` and `sent` made a wrong guess
able to push a chunk past the UDP budget, and an oversized chunk is never
transmitted at all: the failure would have been silence.

## Finding the local lantern (0.1.15)

`status` and `forget` talk to a lantern over a unix socket named after the
lantern's **id**. They defaulted that id to the hostname, which is wrong on any
box where the two differ: bespin reports `Bespin.local` and runs `-id bespin`,
so the default guess pointed at a socket that never existed and the operator
was told no lantern was answering while a healthy one sat in the same
directory. That is a bad answer from a tool whose second rule is that status
must work with the network on fire.

So when no `-id` was typed and the guess does not answer, the commands look at
the lantern sockets in the temp directory and take the one that responds.
Three things keep that from becoming its own bug:

**A socket file is not a lantern.** Only a graceful shutdown unlinks the
socket, so every `kill -9` drill and every disposable swarm leaves one behind
forever. Counting files would make the fallback fail hardest on the boxes that
get exercised most, and worse, report a dead name as the live one. Every
candidate is dialed first, exactly as `serveStatus` has always dialed before
trusting a socket it is about to replace.

**Only sockets this user owns.** On Linux the temp directory is `/tmp`, mode
1777. Globbing it means any local user can drop a `photinus-x.sock` there and
either jam the command with a false ambiguity or answer it with invented fleet
state. A monitoring tool that can be made to lie on purpose is worse than one
that says nothing, so a candidate must be a socket, and must belong to the
caller.

**Two answering lanterns are a question, not a coin toss.** The command lists
them and asks for `-id` or `-socket`. And an id typed on the command line is an
instruction: it is never second-guessed, not even when it points at nothing.

`forget` resolves the same way but announces it, because it writes: it
tombstones a subject and gossips that swarm-wide, and `status` makes a wrong
guess visible by printing the lantern it reached while `forget` would not.

The fallback deliberately stops at the temp directory. A lantern configured
with `socket:` somewhere else is not found, because `status` and `forget` do
not read the config file, and guessing beyond what the file names would be
guessing about another installation's layout.

## Silence is not recovery (0.1.16)

A lantern that was switched off for good
kept paging "recovered", then "down" again, then "flapping", for hours.
Nobody ever said it was up. Its down votes lived for the bare aging
window, ten seconds at the 2s interval. A busy gossip queue delivers some
flashes late, so the fresh down votes sometimes fell from six to three,
under the quorum of four. Decide then answered "up", because up is what a
subject is when not enough lanterns complain. The tracker read that as a
transition and the elected lantern announced the recovery. Every dip also
restarted the alert delay.

Two changes, each one enough to stop the pages on its own:

- The tracker treats "up with no lantern saying up" (`Voters == Votes`)
  like a subject with no voters: unknown, the last state holds, the
  hold-down clock too. A real recovery always has up votes: the lanterns
  that see the box again, the receipt holder for a pulse, the services
  that answer for a blackout.
- Liveness votes carry a TTL of three aging windows, the floor own checks
  already had, so a few late flashes no longer drop a dead lantern under
  quorum at all.

Decide itself is unchanged: status.json and the panel keep their
contract. The TTL is the field wire v1 already carries.
