// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { createRoute, Link } from '@tanstack/react-router'
import {
  AlertTriangle,
  CheckCircle2,
  Download,
  ExternalLink,
  Info,
  Lock,
  RefreshCw,
  Unlock,
} from 'lucide-react'
import { useState } from 'react'
import { api, type EtcdMemberList, type GateVerdict, type NodePlan, type UpgradePlan } from '@/api'
import { BackupsPanel } from '@/components/Backups'
import { DownloadLink } from '@/components/DownloadLink'
import { Problem } from '@/components/Problem'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { formatCount, formatDateTime, formatTime } from '@/lib/format'
import { authenticatedRoute } from '@/routes/__root'

/**
 * Rolling upgrades and etcd management.
 *
 * The thing this screen refuses to do is the point of it. There is no "upgrade
 * to latest" button, because "latest" may be two minors away and Talos does
 * not support skipping one — what replaces it is a chain, listed, each hop a
 * separate run with the health gate re-evaluated in between.
 *
 * And the gate shows its inputs whether it passes or refuses. A gate that only
 * says no is a gate an operator works around; the numbers it decided on are
 * what makes "why did it let that through" answerable too.
 */
export function UpgradesPage() {
  const [cluster, setCluster] = useState('')

  const clusters = useQuery({ queryKey: ['clusters'], queryFn: () => api.clusters.list() })
  const chosen = cluster || clusters.data?.[0]?.id || ''

  return (
    <section className="space-y-5">
      <div>
        <h1 className="font-heading text-xl font-semibold tracking-tight">Upgrades</h1>
        <p className="max-w-prose text-sm text-muted-foreground">
          Rolling Talos and Kubernetes upgrades, node by node, behind a gate that would rather
          refuse than leave the cluster without a quorum.
        </p>
      </div>

      {clusters.isSuccess && clusters.data.length === 0 && (
        <p className="text-sm text-muted-foreground">No clusters yet.</p>
      )}

      {clusters.isSuccess && clusters.data.length > 0 && (
        <div className="max-w-xs space-y-1.5">
          <Label htmlFor="upgrade-cluster">Cluster</Label>
          <Select value={chosen} onValueChange={setCluster}>
            <SelectTrigger id="upgrade-cluster">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {clusters.data.map((c) => (
                <SelectItem key={c.id} value={c.id}>
                  {c.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      )}

      {chosen && (
        <UpgradePanel
          key={chosen}
          cluster={chosen}
          name={clusters.data?.find((c) => c.id === chosen)?.name ?? ''}
        />
      )}
      {chosen && (
        <EtcdPanel
          key={`etcd-${chosen}`}
          cluster={chosen}
          name={clusters.data?.find((c) => c.id === chosen)?.name ?? ''}
        />
      )}
      {chosen && <BackupsPanel cluster={chosen} />}
      {chosen && <LockPanel cluster={chosen} />}
    </section>
  )
}

/* ---------------------------------------------------------------------- */
/* The rolling upgrade                                                     */
/* ---------------------------------------------------------------------- */

export function UpgradePanel({ cluster, name }: { cluster: string; name: string }) {
  const [kubernetes, setKubernetes] = useState(false)
  const [to, setTo] = useState('')
  const [typed, setTyped] = useState('')

  const releases = useQuery({
    queryKey: ['upgrade', 'releases'],
    queryFn: () => api.upgrades.releases(),
  })

  // `target` is for a plan asked for from the update banner, before the form's
  // own state has caught up with the click.
  const plan = useMutation({
    mutationFn: (target?: string) =>
      kubernetes
        ? api.upgrades.planKubernetes(cluster, target ?? to)
        : api.upgrades.plan(cluster, target ?? to),
  })

  const start = useMutation({
    mutationFn: async () => {
      const kind = kubernetes ? 'cluster.upgrade-kubernetes' : 'cluster.upgrade-talos'
      const confirmation = await api.upgrades.confirm(cluster, kind, to, typed)
      return api.upgrades.start(cluster, to, confirmation.token, kubernetes)
    },
  })

  // A plan, the confirmation typed against it and a start already accepted all
  // describe one target. Changing What or To version makes every one of them
  // describe something the form no longer says, and the start button would
  // then launch a rolling upgrade of a version nobody planned.
  const forget = () => {
    plan.reset()
    start.reset()
    setTyped('')
  }
  const changeTo = (value: string) => {
    if (value !== to) forget()
    setTo(value)
  }
  const changeKubernetes = (value: boolean) => {
    if (value !== kubernetes) forget()
    setKubernetes(value)
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Roll the cluster forward</CardTitle>
      </CardHeader>
      <CardContent className="space-y-4">
        <TalosUpdateBanner
          cluster={cluster}
          onPlan={(version) => {
            start.reset()
            setTyped('')
            setKubernetes(false)
            setTo(version)
            plan.mutate(version)
          }}
          planning={plan.isPending}
        />

        <div className="grid gap-3 sm:grid-cols-2">
          <div className="space-y-1.5">
            <Label htmlFor="upgrade-what">What</Label>
            <Select
              value={kubernetes ? 'kubernetes' : 'talos'}
              onValueChange={(value) => changeKubernetes(value === 'kubernetes')}
            >
              <SelectTrigger id="upgrade-what">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="talos">Talos</SelectItem>
                <SelectItem value="kubernetes">Kubernetes</SelectItem>
              </SelectContent>
            </Select>
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="upgrade-to">To version</Label>
            {kubernetes ? (
              <Input
                id="upgrade-to"
                value={to}
                onChange={(e) => changeTo(e.target.value)}
                placeholder="v1.34.1"
              />
            ) : (
              <Select value={to} onValueChange={changeTo}>
                <SelectTrigger id="upgrade-to">
                  <SelectValue placeholder="Choose a version" />
                </SelectTrigger>
                <SelectContent>
                  {(releases.data?.releases ?? []).map((r) => (
                    <SelectItem key={r} value={r}>
                      {r}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            )}
          </div>
        </div>

        {releases.data?.notice && <Notice text={releases.data.notice} />}

        <Button disabled={plan.isPending || !to} onClick={() => plan.mutate(undefined)}>
          {plan.isPending ? 'Checking every node…' : 'Show me what this would do'}
        </Button>
        {plan.error ? <Problem error={plan.error} /> : null}

        {plan.data && (
          <PlanView
            plan={plan.data}
            cluster={cluster}
            snapshotRequired={!kubernetes}
            clusterName={name}
            typed={typed}
            onTyped={setTyped}
            onStart={() => start.mutate()}
            starting={start.isPending}
            startError={start.error}
            started={start.isSuccess}
          />
        )}
      </CardContent>
    </Card>
  )
}

export function PlanView({
  plan,
  cluster,
  snapshotRequired,
  clusterName,
  typed,
  onTyped,
  onStart,
  starting,
  startError,
  started,
}: {
  plan: UpgradePlan
  cluster: string
  /** A Talos upgrade needs a fresh etcd snapshot first; the server refuses
   * the start without one, and the button says so before it is pressed. */
  snapshotRequired: boolean
  clusterName: string
  typed: string
  onTyped: (v: string) => void
  onStart: () => void
  starting: boolean
  startError: unknown
  started: boolean
}) {
  const snapshot = useSafetySnapshot(cluster)
  const snapshotFresh = snapshot.data?.snapshot.fresh === true

  return (
    <div className="space-y-4 border-t border-border pt-4">
      {plan.blocked && <Notice danger text={plan.block_reason} />}

      {/* A target more than one minor away is several runs, and the
          middle ones are not the version anybody wanted. */}
      {plan.chain && plan.chain.length > 1 && (
        <div className="space-y-1.5">
          <p className="text-sm font-medium">This takes more than one run</p>
          <ol className="space-y-1.5">
            {plan.chain.map((step) => (
              <li key={`${step.to.Major}.${step.to.Minor}.${step.to.Patch}`} className="text-sm">
                <span className="font-mono">
                  v{step.to.Major}.{step.to.Minor}.{step.to.Patch}
                </span>
                <span className="ml-2 text-muted-foreground">{step.why}</span>
              </li>
            ))}
          </ol>
        </div>
      )}

      {/* The strand check. Shown whether or not it blocks: "this is fine and
          here is why" is the answer to the question an operator asks when the
          button is enabled. */}
      <Notice danger={plan.strand.blocked} text={plan.strand.sentence} />
      {plan.strand.remedy && <Notice danger text={plan.strand.remedy} />}

      <GatePanel gate={plan.gate_preview} />

      <NodeTable nodes={plan.nodes} />

      {snapshotRequired && <SafetySnapshotStep cluster={cluster} />}

      <div className="space-y-1.5">
        <Label htmlFor="upgrade-typed">
          Type <span className="font-mono">{clusterName}</span> to confirm
        </Label>
        <Input
          id="upgrade-typed"
          value={typed}
          onChange={(e) => onTyped(e.target.value)}
          placeholder={clusterName}
        />
        <p className="text-xs text-muted-foreground">
          A rolling upgrade is not about one machine, so there is no hostname to type. What is at
          risk is the cluster.
        </p>
      </div>

      <Button
        variant="destructive"
        disabled={
          plan.blocked ||
          starting ||
          typed.trim() !== clusterName ||
          (snapshotRequired && !snapshotFresh)
        }
        onClick={onStart}
      >
        {starting ? 'Submitting…' : 'Start the rolling upgrade'}
      </Button>
      {startError ? <Problem error={startError} /> : null}
      {started && (
        <p className="text-sm">
          Accepted as a job.{' '}
          <Link className="underline" to="/jobs">
            Watch it on the jobs page
          </Link>
          . You can stop it after the node it is on.
        </p>
      )}
    </div>
  )
}

/**
 * Is there a newer Talos? The answer comes from what the nodes last reported
 * and the Image Factory's release list, so asking costs no node a connection
 * and starts nothing. "Plan this update" fills the form and shows the plan --
 * it does not start anything either: that is the confirmed, snapshotted flow
 * below.
 */
export function TalosUpdateBanner({
  cluster,
  onPlan,
  planning,
}: {
  cluster: string
  onPlan: (version: string) => void
  planning: boolean
}) {
  const check = useQuery({
    queryKey: ['upgrade', 'talos-check'],
    queryFn: () => api.upgrades.talosCheck(),
    staleTime: 10 * 60_000,
    retry: false,
  })
  const mine = check.data?.clusters.find((c) => c.cluster === cluster)

  return (
    <div className="space-y-2 rounded-md border border-border p-3">
      <div className="flex flex-wrap items-center gap-2">
        <p className="text-sm font-medium">Talos update</p>
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={check.isFetching}
          onClick={() => void check.refetch()}
        >
          <RefreshCw aria-hidden="true" className={check.isFetching ? 'animate-spin' : ''} />
          {check.isFetching ? 'Looking…' : 'Check for a Talos update'}
        </Button>
      </div>

      {check.error ? <Problem error={check.error} /> : null}

      {mine && !mine.available && (
        <p className="text-sm text-muted-foreground">
          {mine.reason || 'No newer Talos release for this cluster.'}
          {mine.current.length > 0 && (
            <span className="ml-1 font-mono text-xs">({mine.current.join(', ')})</span>
          )}
        </p>
      )}

      {mine?.available && (
        <div className="space-y-2">
          <p className="text-sm">
            <span className="font-semibold">Talos {mine.newest} is available.</span>{' '}
            <span className="text-muted-foreground">
              This cluster runs <span className="font-mono">{mine.current.join(', ')}</span>.
              {mine.runs > 1 &&
                ` Talos upgrades one minor at a time, so this is ${mine.runs} runs; the first installs ${mine.next}.`}
            </span>
          </p>
          <div className="flex flex-wrap items-center gap-2">
            <Button type="button" size="sm" disabled={planning} onClick={() => onPlan(mine.next)}>
              {planning ? 'Checking every node…' : `Plan the update to ${mine.next}`}
            </Button>
            <a
              className="inline-flex items-center gap-1 text-sm underline max-md:min-h-11"
              href={mine.notes_url}
              target="_blank"
              rel="noreferrer noopener"
            >
              Release notes of {mine.next}
              <ExternalLink aria-hidden="true" className="size-3.5" />
            </a>
          </div>
          <p className="max-w-prose text-xs text-muted-foreground">
            Read the release notes first, as Talos asks. Nothing starts from here: the plan shows
            every node, the start needs a fresh etcd snapshot of this cluster and the cluster's name
            typed.
          </p>
        </div>
      )}
    </div>
  )
}

function useSafetySnapshot(cluster: string) {
  return useQuery({
    queryKey: ['upgrade', 'snapshot', cluster],
    queryFn: () => api.upgrades.snapshotState(cluster),
    // The hour runs out while the screen is open; the button must notice.
    refetchInterval: 30_000,
  })
}

/**
 * The etcd snapshot a Talos upgrade may not start without, taken by this
 * instance and kept on it. Talos asks for one before an upgrade because a
 * cluster that loses its quorum comes back from a snapshot or not at all, and
 * a rolling upgrade is the operation that can cost one. The server refuses the
 * start without it; this step is where it is taken.
 */
export function SafetySnapshotStep({ cluster }: { cluster: string }) {
  const qc = useQueryClient()
  const state = useSafetySnapshot(cluster)
  const take = useMutation({
    mutationFn: () => api.upgrades.takeSnapshot(cluster),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['upgrade', 'snapshot', cluster] }),
  })

  const snap = state.data?.snapshot
  const fresh = snap?.fresh === true
  const usable = state.data?.available !== false

  return (
    <div className="space-y-2 rounded-md border border-border p-3">
      <p className="flex items-center gap-2 text-sm font-medium">
        {fresh ? (
          <CheckCircle2 aria-hidden="true" className="size-4" />
        ) : (
          <AlertTriangle aria-hidden="true" className="size-4 text-destructive" />
        )}
        etcd snapshot {fresh ? 'is fresh' : 'is required first'}
      </p>
      <p className="max-w-prose text-sm text-muted-foreground">
        {!usable
          ? 'This instance has nowhere to keep a snapshot, so a Talos upgrade cannot be started from it.'
          : fresh && snap
            ? `Taken ${formatTime(snap.taken_at)}, ${(snap.bytes / 1_048_576).toFixed(1)} MiB, good until ${formatTime(snap.valid_until)}. Kept on this server, not in backups.`
            : snap?.present
              ? `The newest is from ${formatDateTime(snap.taken_at)}, older than the ${snap.max_age_minutes} minutes an upgrade may start on.`
              : 'There is none for this cluster yet. It is the one thing that brings the cluster back if a node takes its quorum with it.'}
      </p>
      <Button
        type="button"
        size="sm"
        variant="outline"
        disabled={take.isPending || !usable}
        onClick={() => take.mutate()}
      >
        <Download aria-hidden="true" />
        {take.isPending
          ? 'Taking the snapshot…'
          : fresh
            ? 'Take a new one'
            : 'Take the snapshot now'}
      </Button>
      {take.error ? <Problem error={take.error} /> : null}
    </div>
  )
}

/**
 * The gate "shows its inputs", on the screen.
 *
 * The numbers are here whether the gate passed or refused. A gate that only
 * says no is a gate an operator works around, and one that says yes without
 * saying why is one nobody can check.
 */
export function GatePanel({ gate }: { gate: GateVerdict }) {
  const input = gate.input

  return (
    <div className="space-y-2 rounded-md border border-border p-3">
      <p className="flex items-center gap-2 text-sm font-medium">
        {gate.ok ? (
          <CheckCircle2 aria-hidden="true" className="size-4" />
        ) : (
          <AlertTriangle aria-hidden="true" className="size-4 text-destructive" />
        )}
        Health gate {gate.ok ? 'passes right now' : 'refuses'}
      </p>

      {gate.reason && <p className="max-w-prose text-sm text-muted-foreground">{gate.reason}</p>}

      <dl className="grid gap-2 text-sm sm:grid-cols-3">
        <div>
          <dt className="text-xs text-muted-foreground">Voting etcd members</dt>
          <dd>{input.voting}</dd>
        </div>
        <div>
          <dt className="text-xs text-muted-foreground">Largest raft lag</dt>
          <dd>{input.max_raft_lag}</dd>
        </div>
        <div>
          <dt className="text-xs text-muted-foreground">Alarms</dt>
          <dd>{input.alarms?.length ? input.alarms.map((a) => a.Type).join(', ') : 'none'}</dd>
        </div>
      </dl>

      {input.unreachable && input.unreachable.length > 0 && (
        <p className="text-sm text-destructive">Did not answer: {input.unreachable.join(', ')}</p>
      )}

      <p className="text-xs text-muted-foreground">
        This is the gate as it stands now. The gate that decides runs again before every node — the
        second node is taken down in a cluster the first one just changed.
      </p>
    </div>
  )
}

function NodeTable({ nodes }: { nodes: NodePlan[] }) {
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>Node</TableHead>
          <TableHead>Role</TableHead>
          <TableHead>From</TableHead>
          <TableHead>Installs</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {nodes.map((n) => (
          <TableRow key={n.machine}>
            <TableCell>
              <span className="font-mono text-xs">{n.hostname || n.machine}</span>
              {n.skipped && (
                <Badge className="ml-2" variant="outline">
                  skipped
                </Badge>
              )}
              {n.blocked && (
                <Badge className="ml-2" variant="destructive">
                  blocked
                </Badge>
              )}
              {(n.skip_reason || n.block_reason) && (
                <p className="mt-1 max-w-prose text-xs text-muted-foreground">
                  {n.skip_reason || n.block_reason}
                </p>
              )}
              {/* Both lists, so the operator can see the difference
                  rather than take it on trust. */}
              {n.kernel_args?.drifted && (
                <dl className="mt-1 space-y-0.5 text-xs">
                  {n.kernel_args.only_on_node && n.kernel_args.only_on_node.length > 0 && (
                    <div>
                      <dt className="inline text-muted-foreground">Only on the node: </dt>
                      <dd className="inline font-mono">{n.kernel_args.only_on_node.join(' ')}</dd>
                    </div>
                  )}
                  {n.kernel_args.only_in_config && n.kernel_args.only_in_config.length > 0 && (
                    <div>
                      <dt className="inline text-muted-foreground">Only in the configuration: </dt>
                      <dd className="inline font-mono">{n.kernel_args.only_in_config.join(' ')}</dd>
                    </div>
                  )}
                </dl>
              )}
            </TableCell>
            <TableCell>{n.role}</TableCell>
            <TableCell className="font-mono text-xs">{n.from || '—'}</TableCell>
            <TableCell>
              {/* The installer is shown per node, because its failure
                  is silent: install a stock image on a node built from a
                  Factory one and every extension it has is gone. */}
              <span className="break-all font-mono text-[11px]">{n.installer || '—'}</span>
              {n.schematic_sentence && (
                <p className="mt-1 max-w-prose text-xs text-muted-foreground">
                  {n.schematic_sentence}
                </p>
              )}
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}

/* ---------------------------------------------------------------------- */
/* etcd                                                                    */
/* ---------------------------------------------------------------------- */

export function EtcdPanel({ cluster, name }: { cluster: string; name: string }) {
  const members = useQuery({
    queryKey: ['etcd', cluster],
    queryFn: () => api.etcd.members(cluster),
  })

  const remove = useMutation({
    mutationFn: (id: string) => api.etcd.removeMember(cluster, id),
    onSuccess: () => members.refetch(),
  })

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">etcd</CardTitle>
      </CardHeader>
      <CardContent className="space-y-4">
        {members.error ? <Problem error={members.error} /> : null}
        {members.data && <MemberTable list={members.data} onRemove={remove.mutate} />}
        {remove.error ? <Problem error={remove.error} /> : null}

        {/* The etcd snapshot. A link rather than a fetch: the browser streams
            a database to disk instead of holding it in memory. */}
        <DownloadLink
          className="inline-flex items-center gap-2 text-sm underline"
          what={`etcd snapshot of ${name}`}
          href={api.etcd.snapshotURL(cluster)}
        >
          <Download aria-hidden="true" className="size-4" />
          Download an etcd snapshot
        </DownloadLink>
        <p className="max-w-prose text-xs text-muted-foreground">
          A snapshot through the etcd API is a consistent point-in-time copy and needs a quorum. A
          cluster that has lost one cannot answer that, so this fails there — what is left then is
          the member's own database file, copied off the node, which is not the same thing.
        </p>

        {/*
          Restoring lives here now, and the argument that used to say it should
          not is answered rather than dropped. It said: a restore runs on
          exactly one control-plane node, because doing it on two produces two
          clusters that each believe they are the original, and that is a
          decision for somebody at a console rather than a button in a browser
          during an incident.

          The first half of that is a property this route has: it names a
          machine, and the typed confirmation is that machine's own id rather
          than a word. The second half is why the panel spends more space on
          what has to happen first than on the button -- every control-plane
          node's EPHEMERAL partition has to be wiped by hand, and nothing here
          does that for anybody.
        */}
        <AutoRestorePanel cluster={cluster} name={name} />

        <details className="space-y-3">
          <summary className="cursor-pointer text-sm max-md:flex max-md:min-h-11 max-md:items-center">
            Restore by hand onto a node that is already empty
          </summary>
          <RestorePanel cluster={cluster} />
        </details>
      </CardContent>
    </Card>
  )
}

/**
 * Restoring a cluster's etcd from a snapshot.
 *
 * The panel is mostly sentences, and that is the design rather than padding.
 * The operation itself is a file, a node and a button; what an operator needs
 * before pressing it is what it costs and what it does not do for them. This
 * screen used to say the product could not restore at all, with an argument
 * for why a browser is the wrong place for one. The argument is answered in
 * the code -- one named node, confirmed by its own id -- and what remains of
 * it is here, where somebody forms the belief.
 */
function RestorePanel({ cluster }: { cluster: string }) {
  const machines = useQuery({ queryKey: ['machines'], queryFn: () => api.machines.list() })

  const [target, setTarget] = useState('')
  const [file, setFile] = useState<File | null>(null)
  const [skipHashCheck, setSkipHashCheck] = useState(false)
  const [typed, setTyped] = useState('')

  const controlPlanes = (machines.data ?? []).filter(
    (m) => m.cluster === cluster && m.role === 'controlplane',
  )

  const restore = useMutation({
    mutationFn: () => {
      if (file === null) {
        throw new Error('no snapshot chosen')
      }
      return api.etcd.restore(target, file, skipHashCheck)
    },
  })

  // Every one of these is a way to restore onto the wrong thing or nothing.
  const ready = target !== '' && file !== null && typed === target

  return (
    <section className="space-y-3 rounded-md border border-destructive/40 p-4">
      <h3 className="text-sm font-medium">Restore this cluster's etcd</h3>

      <p className="max-w-prose text-xs text-muted-foreground">
        A restore starts the cluster's etcd again from the snapshot. Everything written since it was
        taken is gone — every object created, every change applied, every secret rotated.
      </p>
      <p className="max-w-prose text-xs text-muted-foreground">
        <strong>It only works on a node with no etcd data.</strong> Talos does not replace a running
        etcd. First wipe the EPHEMERAL partition of every control-plane node, for example with{' '}
        <code>
          talosctl -n &lt;node&gt; reset --graceful=false --reboot --system-labels-to-wipe=EPHEMERAL
        </code>
        , which destroys everything in that partition. Nothing here does that for you. Then restore
        onto one of them; the others join it by themselves. This is what you do when the alternative
        is rebuilding the cluster.
      </p>

      <div className="max-w-md space-y-1.5">
        <Label htmlFor="restore-target">Restore onto</Label>
        <Select value={target} onValueChange={setTarget}>
          <SelectTrigger id="restore-target" className="h-8">
            <SelectValue placeholder="Choose a control-plane node" />
          </SelectTrigger>
          <SelectContent>
            {controlPlanes.map((m) => (
              <SelectItem key={m.id} value={m.id}>
                {m.hostname.value || m.id}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>

      <div className="max-w-md space-y-1.5">
        <Label htmlFor="restore-file">Snapshot</Label>
        <Input
          id="restore-file"
          type="file"
          className="h-8"
          onChange={(event) => setFile(event.target.files?.[0] ?? null)}
        />
      </div>

      <label className="flex max-w-prose items-start gap-2 text-xs">
        <input
          type="checkbox"
          className="mt-0.5"
          checked={skipHashCheck}
          onChange={(event) => setSkipHashCheck(event.target.checked)}
          aria-label="Skip the snapshot's integrity check"
        />
        <span className="text-muted-foreground">
          Skip the snapshot's integrity check. Turn this on <em>only</em> for a copy of a node's
          etcd data directory — such a copy has no hash to check, and it is what you are left with
          on a cluster that had already lost quorum. For a snapshot downloaded from this screen,
          leaving it off is the one check that catches a truncated file.
        </span>
      </label>

      {target !== '' && (
        <div className="max-w-md space-y-1.5">
          <Label htmlFor="restore-confirm">
            Type the node's id to confirm: <code className="text-[11px]">{target}</code>
          </Label>
          <Input
            id="restore-confirm"
            value={typed}
            onChange={(event) => setTyped(event.target.value)}
            placeholder={target}
          />
        </div>
      )}

      <Button
        type="button"
        variant="destructive"
        disabled={!ready || restore.isPending}
        onClick={() => restore.mutate()}
      >
        {restore.isPending ? 'Restoring…' : 'Restore etcd from this snapshot'}
      </Button>

      {restore.error ? <Problem error={restore.error} /> : null}
      {restore.data && (
        <p role="status" className="max-w-prose text-xs">
          Uploaded {formatCount(restore.data.uploaded_bytes)} bytes and the node accepted the
          restore. {restore.data.notice}
        </p>
      )}
    </section>
  )
}

/**
 * Wiping and restoring as one job.
 *
 * Three presses in order: upload and check the snapshot, look at what would be
 * wiped, then type the cluster's name. Nothing reaches a node before the last.
 */
export function AutoRestorePanel({ cluster, name }: { cluster: string; name: string }) {
  const machines = useQuery({ queryKey: ['machines'], queryFn: () => api.machines.list() })
  const controlPlanes = (machines.data ?? []).filter(
    (m) => m.cluster === cluster && m.role === 'controlplane',
  )

  const [file, setFile] = useState<File | null>(null)
  const [skipHashCheck, setSkipHashCheck] = useState(false)
  const [target, setTarget] = useState('')
  const [typed, setTyped] = useState('')
  const [otherCluster, setOtherCluster] = useState(false)
  const [acknowledged, setAcknowledged] = useState<string[]>([])
  const [settleTyped, setSettleTyped] = useState('')

  const stage = useMutation({
    mutationFn: () => {
      if (file === null) {
        throw new Error('no snapshot chosen')
      }
      return api.etcd.stageSnapshot(cluster, file, skipHashCheck, otherCluster)
    },
  })
  const plan = useMutation({
    mutationFn: () => api.etcd.restorePlan(cluster, stage.data?.sha256 ?? '', target),
  })
  const run = useMutation({
    mutationFn: () => {
      const p = plan.data
      if (p === undefined) {
        throw new Error('no plan')
      }
      return api.etcd.restoreRun(
        cluster,
        {
          snapshot: p.snapshot.sha256,
          target: p.target,
          nodes: p.nodes.map((n) => n.machine),
          acknowledged,
        },
        typed,
      )
    },
  })
  const settle = useMutation({ mutationFn: () => api.etcd.restoreSettle(cluster, settleTyped) })

  // What was looked at has to be what is started.
  const forget = () => {
    plan.reset()
    run.reset()
    setTyped('')
    setAcknowledged([])
  }

  return (
    <section className="space-y-3 rounded-md border border-destructive/40 p-4">
      <h3 className="text-sm font-medium">Wipe and restore this cluster's etcd</h3>

      <p className="max-w-prose text-xs text-muted-foreground">
        For a cluster that cannot be repaired. It wipes the EPHEMERAL partition of every
        control-plane node (and a separate ETCD volume, if there is one), restores the snapshot onto
        one of them and waits for the others to join. Every control-plane node has to answer.
      </p>
      <p className="max-w-prose text-xs">
        <strong>
          All local data on EPHEMERAL is lost, including the volumes of workloads that run on the
          control-plane nodes.
        </strong>{' '}
        STATE and user disks are not touched. Everything written to the cluster since the snapshot
        was taken is gone.
      </p>

      <div className="max-w-md space-y-1.5">
        <Label htmlFor="auto-restore-file">Snapshot file</Label>
        <Input
          id="auto-restore-file"
          type="file"
          className="h-8"
          onChange={(event) => {
            setFile(event.target.files?.[0] ?? null)
            stage.reset()
            forget()
          }}
        />
      </div>

      <label className="flex max-w-prose items-start gap-2 text-xs">
        <input
          type="checkbox"
          className="mt-0.5"
          checked={skipHashCheck}
          onChange={(event) => {
            setSkipHashCheck(event.target.checked)
            stage.reset()
            forget()
          }}
          aria-label="The file is a copy of a data directory"
        />
        <span className="text-muted-foreground">
          The file is a copy of a node's etcd data directory and carries no hash. Leave this off for
          a snapshot downloaded from this screen.
        </span>
      </label>

      <label className="flex max-w-prose items-start gap-2 text-xs">
        <input
          type="checkbox"
          className="mt-0.5"
          checked={otherCluster}
          onChange={(event) => {
            setOtherCluster(event.target.checked)
            stage.reset()
            forget()
          }}
          aria-label="Accept a snapshot made under another certificate authority"
        />
        <span className="text-muted-foreground">
          Accept a snapshot made under another certificate authority. Only for one of this cluster
          from before its Kubernetes authority was replaced.
        </span>
      </label>

      <Button
        type="button"
        variant="outline"
        disabled={file === null || stage.isPending}
        onClick={() => stage.mutate()}
      >
        {stage.isPending ? 'Uploading…' : 'Upload and check the snapshot'}
      </Button>
      {stage.error ? <Problem error={stage.error} /> : null}

      {stage.data && (
        <>
          <p role="status" className="text-xs">
            Stored: {formatCount(stage.data.bytes)} bytes,{' '}
            {stage.data.hashed ? 'hash verified' : 'no hash to verify'}.
          </p>
          <div className="max-w-md space-y-1.5">
            <Label htmlFor="auto-restore-target">Recover on</Label>
            <Select
              value={target}
              onValueChange={(value) => {
                setTarget(value)
                forget()
              }}
            >
              <SelectTrigger id="auto-restore-target" className="h-8">
                <SelectValue placeholder="Choose a control-plane node" />
              </SelectTrigger>
              <SelectContent>
                {controlPlanes.map((m) => (
                  <SelectItem key={m.id} value={m.id}>
                    {m.hostname.value || m.id}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <Button
            type="button"
            variant="outline"
            disabled={target === '' || plan.isPending}
            onClick={() => plan.mutate()}
          >
            {plan.isPending ? 'Looking…' : 'Show what will happen'}
          </Button>
          {plan.error ? <Problem error={plan.error} /> : null}
        </>
      )}

      {plan.data && (
        <div className="space-y-3">
          {plan.data.recovery_sent && (
            <p className="max-w-prose text-xs">
              A recovery was already sent to this cluster and not seen to succeed, so nothing is
              wiped. The snapshot is only sent again.
            </p>
          )}
          <ul aria-label="Control-plane nodes in this restore" className="text-xs">
            {plan.data.nodes.map((n) => (
              <li key={n.machine}>
                <strong>{n.hostname || n.machine}</strong>:{' '}
                {n.has_etcd_data
                  ? `${n.volumes.join(' and ')} will be wiped and the node rebooted`
                  : 'already has no etcd data and is not wiped'}
                {n.machine === plan.data.target ? '; the snapshot is restored here' : ''}
              </li>
            ))}
          </ul>
          {plan.data.warnings.map((warning) => (
            <Notice key={warning} text={warning} danger />
          ))}
          {plan.data.acknowledge.map((point) => (
            <label key={point} className="flex max-w-prose items-start gap-2 text-xs">
              <input
                type="checkbox"
                className="mt-0.5"
                checked={acknowledged.includes(point)}
                onChange={(event) =>
                  setAcknowledged((before) =>
                    event.target.checked ? [...before, point] : before.filter((p) => p !== point),
                  )
                }
              />
              <span>I know that {point}.</span>
            </label>
          ))}
          <div className="max-w-md space-y-1.5">
            <Label htmlFor="auto-restore-confirm">
              Type the cluster's name to confirm: <code className="text-[11px]">{name}</code>
            </Label>
            <Input
              id="auto-restore-confirm"
              value={typed}
              onChange={(event) => setTyped(event.target.value)}
            />
          </div>
          <Button
            type="button"
            variant="destructive"
            disabled={
              name === '' ||
              typed !== name ||
              plan.data.acknowledge.some((point) => !acknowledged.includes(point)) ||
              run.isPending ||
              run.isSuccess
            }
            onClick={() => run.mutate()}
          >
            {run.isPending ? 'Starting…' : 'Wipe and restore'}
          </Button>
          {run.error ? <Problem error={run.error} /> : null}
          {run.isSuccess && (
            <p role="status" className="text-xs">
              Started. Follow it under{' '}
              <a className="underline" href="/jobs">
                Jobs
              </a>
              . If it stops, its last step says what to do next.
            </p>
          )}
        </div>
      )}

      <details>
        <summary className="cursor-pointer text-xs max-md:flex max-md:min-h-11 max-md:items-center">
          Settle an unfinished restore
        </summary>
        <div className="max-w-md space-y-2 pt-2">
          <p className="text-xs text-muted-foreground">
            After a recovery has been sent, no restore wipes this cluster again until it was seen
            healthy. Settle it only after you have checked the cluster yourself; the next restore
            may then wipe again.
          </p>
          <Label htmlFor="auto-restore-settle">Cluster name, to settle</Label>
          <Input
            id="auto-restore-settle"
            value={settleTyped}
            onChange={(event) => setSettleTyped(event.target.value)}
          />
          <Button
            type="button"
            variant="outline"
            disabled={name === '' || settleTyped !== name || settle.isPending}
            onClick={() => settle.mutate()}
          >
            Settle
          </Button>
          {settle.error ? <Problem error={settle.error} /> : null}
          {settle.isSuccess && (
            <p role="status" className="text-xs">
              Settled.
            </p>
          )}
        </div>
      </details>
    </section>
  )
}

export function MemberTable({
  list,
  onRemove,
}: {
  list: EtcdMemberList
  onRemove: (id: string) => void
}) {
  return (
    <div className="space-y-2">
      <p className="text-sm text-muted-foreground">{list.sentence}</p>
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Member</TableHead>
            <TableHead>Votes</TableHead>
            <TableHead />
          </TableRow>
        </TableHeader>
        <TableBody>
          {list.members.map((m) => (
            <TableRow key={m.id}>
              {/* Hostname first, hex id behind it. */}
              <TableCell className="text-sm">{m.name}</TableCell>
              <TableCell>
                {m.voting ? (
                  <Badge variant="secondary">voting</Badge>
                ) : (
                  <Badge variant="outline">learner</Badge>
                )}
              </TableCell>
              <TableCell className="text-right">
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={m.voting && list.tolerates === 0}
                  onClick={() => onRemove(m.id)}
                >
                  Remove
                </Button>
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  )
}

/* ---------------------------------------------------------------------- */
/* The per-node lock                                                       */
/* ---------------------------------------------------------------------- */

function LockPanel({ cluster }: { cluster: string }) {
  const machines = useQuery({ queryKey: ['machines'], queryFn: () => api.machines.list() })
  const [reason, setReason] = useState('')

  const lock = useMutation({
    mutationFn: ({ id, locked }: { id: string; locked: boolean }) =>
      api.machineLock.set(id, locked, locked ? reason : ''),
    onSuccess: () => machines.refetch(),
  })

  const nodes = (machines.data ?? []).filter((m) => m.cluster === cluster)

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Nodes rolling operations skip</CardTitle>
      </CardHeader>
      <CardContent className="space-y-4">
        <p className="max-w-prose text-sm text-muted-foreground">
          A locked node is walked past rather than failing the run. The lock is a note this
          installation keeps about what it should not do, so it works on a node that is not
          answering — which is when you most want to set one.
        </p>

        <div className="max-w-md space-y-1.5">
          <Label htmlFor="lock-reason">Reason</Label>
          <Input
            id="lock-reason"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            placeholder="the database on this one moves first"
          />
          <p className="text-xs text-muted-foreground">
            Required when locking. A lock nobody can explain is a lock the next person clears
            because it is in the way.
          </p>
        </div>

        <Table>
          <TableBody>
            {nodes.map((m) => (
              <TableRow key={m.id}>
                <TableCell className="font-mono text-xs">
                  {m.hostname.value || m.id}
                  {m.lock_reason && (
                    <p className="mt-1 text-xs text-muted-foreground">{m.lock_reason}</p>
                  )}
                </TableCell>
                <TableCell className="text-right">
                  <Button
                    size="sm"
                    variant="ghost"
                    disabled={lock.isPending || (!m.locked && !reason.trim())}
                    onClick={() => lock.mutate({ id: m.id, locked: !m.locked })}
                  >
                    {m.locked ? (
                      <>
                        <Unlock aria-hidden="true" className="size-4" /> Unlock
                      </>
                    ) : (
                      <>
                        <Lock aria-hidden="true" className="size-4" /> Lock
                      </>
                    )}
                  </Button>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
        {lock.error ? <Problem error={lock.error} /> : null}
      </CardContent>
    </Card>
  )
}

/* ---------------------------------------------------------------------- */

function Notice({ text, danger }: { text: string; danger?: boolean }) {
  if (!text) return null
  return (
    <p
      className={
        danger
          ? 'flex max-w-prose gap-2 rounded-md border border-destructive/50 p-2.5 text-sm'
          : 'flex max-w-prose gap-2 rounded-md border border-border p-2.5 text-sm text-muted-foreground'
      }
    >
      {danger ? (
        <AlertTriangle aria-hidden="true" className="mt-0.5 size-4 shrink-0 text-destructive" />
      ) : (
        <Info aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
      )}
      <span>{text}</span>
    </p>
  )
}

export const upgradesRoute = createRoute({
  getParentRoute: () => authenticatedRoute,
  path: '/upgrades',
  component: UpgradesPage,
})
