// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { type FormEvent, type ReactNode, useId, useState } from 'react'
import { type AlertingTest, type AlertingUpdate, type AlertingView, api } from '@/api'
import { DataTable } from '@/components/DataTable'
import { Problem } from '@/components/Problem'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { formatDateTime } from '@/lib/format'

/**
 * Where alerts go, and what became of them.
 *
 * # The address only goes in
 *
 * It may carry a token, so nothing here ever fills the field from the server,
 * and after a save the field is empty again. The page is not the only place a
 * typed value stays: react-query keeps the variables of a mutation in its cache
 * for five minutes after the component let go of it. So the mutation that
 * carries the address is reset as soon as it succeeded and is collected at once
 * (`gcTime: 0`), which also covers a save that failed and a card that was left.
 *
 * # The sentences are the server's
 *
 * What is open and what happened is printed as it arrives. The one exception is
 * how an attempt went: that arrives as one of a fixed set of words, never as a
 * text of the other end, and the sentence for each word is below.
 */
export function AlertingCard() {
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Alerts</CardTitle>
      </CardHeader>
      <CardContent>
        <Alerting />
      </CardContent>
    </Card>
  )
}

const QUERY_KEY = ['alerting']

/** Between two passes of the server is 30 seconds. */
const REFRESH_MS = 15_000

function Alerting() {
  const query = useQuery({
    queryKey: QUERY_KEY,
    queryFn: () => api.alerting.get(),
    refetchInterval: REFRESH_MS,
  })

  return (
    <div className="space-y-5 text-sm">
      <p className="max-w-prose text-muted-foreground">
        A message to one webhook when something starts needing attention, gets worse or is fine
        again: one per change, not one per check.
      </p>
      {query.error ? <Problem error={query.error} /> : null}
      {query.data ? <Channel view={query.data} /> : null}
      {query.data === undefined && !query.error ? (
        <p className="text-muted-foreground">Loading…</p>
      ) : null}
    </div>
  )
}

function Channel({ view }: { view: AlertingView }) {
  const queryClient = useQueryClient()
  const [address, setAddress] = useState('')
  const [tested, setTested] = useState<AlertingTest | null>(null)

  const configure = useMutation({
    mutationFn: (update: AlertingUpdate) => api.alerting.configure(update),
    gcTime: 0,
    onSuccess: async (next, update) => {
      // A read still under way may hold the setting as it was, and would put it
      // back over the answer: a switch would flip back, and the next one would
      // be worked out from the old state. Cancelled here and not before the
      // save, because a save can wait a long time for a password.
      await queryClient.cancelQueries({ queryKey: QUERY_KEY })
      // The answer holds no address, so it can be the cached view as it is.
      queryClient.setQueryData(QUERY_KEY, next)
      if (update.url !== undefined) {
        setAddress('')
        setTested(null)
      }
      configure.reset()
    },
  })

  const test = useMutation({
    mutationFn: () => api.alerting.test(),
    gcTime: 0,
    onSuccess: (result) => {
      setTested(result)
      test.reset()
      void queryClient.invalidateQueries({ queryKey: QUERY_KEY })
    },
  })

  function save(event: FormEvent) {
    event.preventDefault()
    if (address !== '') configure.mutate({ url: address })
  }

  function setKind(kind: string, enabled: boolean) {
    const off = view.kinds
      .filter((k) => (k.kind === kind ? !enabled : !k.enabled))
      .map((k) => k.kind)
    configure.mutate({ disabled_kinds: off })
  }

  const busy = configure.isPending
  const plainElsewhere =
    address === ''
      ? view.target?.plain === true && !view.target.loopback
      : isPlainElsewhere(address)
  const lastTest = tested ?? view.last_test

  return (
    <>
      <Standing view={view} />

      <form className="space-y-2" onSubmit={save}>
        <Label htmlFor="alerting-address">Webhook address</Label>
        <div className="flex flex-wrap gap-2">
          <Input
            id="alerting-address"
            type="password"
            autoComplete="new-password"
            className="w-96 max-md:h-11 max-md:w-full"
            placeholder="https://ntfy.example.com/holzkube"
            value={address}
            onChange={(event) => setAddress(event.target.value)}
          />
          <Button type="submit" className="max-md:h-11" disabled={address === '' || busy}>
            Save address
          </Button>
          {view.configured ? (
            <Button
              type="button"
              variant="outline"
              className="max-md:h-11"
              disabled={busy}
              onClick={() => configure.mutate({ url: '' })}
            >
              Remove address
            </Button>
          ) : null}
        </div>

        {plainElsewhere ? (
          <p className="max-w-prose rounded-md border border-amber-600/40 bg-amber-500/10 p-2.5">
            This is an http:// address on another machine: the token in it travels unencrypted. Use
            https:// where the service offers it.
          </p>
        ) : null}

        {/* Said before the button is pressed: all of it is too late after. */}
        <ul className="max-w-prose list-disc space-y-1 pl-4 text-muted-foreground text-xs">
          <li>
            The address is a secret and may carry a token. It is stored on this machine and never
            shown again, only its scheme, host and port.
          </li>
          <li>
            {view.dry_run
              ? 'This is a dry run: saving an address sends no confirmation message.'
              : 'Saving a new address sends one confirmation message to it, as soon as alerts are on.'}
          </li>
          <li>
            The receiver is told the names of your clusters and nodes, and for a full disk the
            mountpoint, a volume you named yourself included.
          </li>
          <li>
            Nothing is sent while this machine is off, and no heartbeat tells the receiver that it
            is.
          </li>
        </ul>
      </form>

      {configure.error ? <Problem error={configure.error} /> : null}

      <fieldset className="space-y-2">
        <legend className="sr-only">What is sent</legend>
        <Switch
          label="Send alerts"
          checked={view.enabled}
          disabled={busy || !view.configured}
          onChange={(enabled) => configure.mutate({ enabled })}
        />
        <p className="text-muted-foreground text-xs">What is watched:</p>
        <div className="grid gap-x-4 gap-y-1 sm:grid-cols-2 lg:grid-cols-4">
          {view.kinds.map((k) => (
            <Switch
              key={k.kind}
              label={k.label}
              checked={k.enabled}
              disabled={busy}
              onChange={(enabled) => setKind(k.kind, enabled)}
            />
          ))}
        </div>
      </fieldset>

      <div className="space-y-2">
        <Button
          type="button"
          variant="outline"
          className="max-md:h-11"
          disabled={!view.configured || view.dry_run || test.isPending}
          onClick={() => test.mutate()}
        >
          {test.isPending ? 'Sending…' : 'Send test message'}
        </Button>
        {view.dry_run ? (
          <p className="text-muted-foreground text-xs">
            There is no test message in a dry run: this instance sends nothing.
          </p>
        ) : null}
        {test.error ? <Problem error={test.error} /> : null}
        {lastTest ? (
          <p role="status">
            Test message of {formatDateTime(lastTest.at)}:{' '}
            {howItWent(lastTest.class, lastTest.status)}
          </p>
        ) : null}
      </div>

      {view.delivering ? (
        <Section title="Delivering now">
          <p>
            A message of {formatDateTime(view.delivering.at)} is on its way,{' '}
            {attempts(view.delivering.attempts)} so far.
            {view.delivering.class === '' ? '' : ` ${howItWent(view.delivering.class, 0)}`}
            {view.delivering.next_attempt_at
              ? ` Next attempt ${formatDateTime(view.delivering.next_attempt_at)}.`
              : ''}
          </p>
        </Section>
      ) : null}

      <Section title="Last delivery">
        {view.last_delivery ? (
          <p>
            {formatDateTime(view.last_delivery.at)}:{' '}
            {howItWent(view.last_delivery.class, view.last_delivery.status)}{' '}
            {attempts(view.last_delivery.attempts)}.
            {view.last_delivery.next_attempt_at
              ? ` What was not told is tried again ${formatDateTime(view.last_delivery.next_attempt_at)}.`
              : ''}
          </p>
        ) : (
          <p className="text-muted-foreground">Nothing has been sent yet.</p>
        )}
      </Section>

      <Section title="Open now">
        <OpenList view={view} />
      </Section>

      <Section title="Recent events">
        <Events view={view} />
      </Section>
    </>
  )
}

const STATES: Record<AlertingView['state'], { word: string; sentence: string }> = {
  'not-set-up': { word: 'Not set up', sentence: 'Nothing is sent until an address is entered.' },
  on: { word: 'On', sentence: 'Changes are sent to' },
  paused: { word: 'Paused', sentence: 'Nothing is sent while alerts are off. The address goes to' },
  'dry-run': { word: 'Dry-run', sentence: 'The address goes to' },
}

function Standing({ view }: { view: AlertingView }) {
  const { word, sentence } = STATES[view.state]
  return (
    <div className="space-y-1">
      <p className="flex flex-wrap items-baseline gap-x-2">
        <span className="font-medium">{word}</span>
        <span className="text-muted-foreground">{sentence}</span>
        {view.target ? (
          <span className="break-all font-mono text-xs">{view.target.display}</span>
        ) : null}
      </p>
      {view.dry_run ? (
        <p className="max-w-prose rounded-md border border-amber-600/40 bg-amber-500/10 p-2.5">
          This instance runs with --dry-run: conditions are evaluated and listed here, and nothing
          is sent.
        </p>
      ) : null}
    </div>
  )
}

function Switch({
  label,
  checked,
  disabled,
  onChange,
}: {
  label: string
  checked: boolean
  disabled: boolean
  onChange: (checked: boolean) => void
}) {
  return (
    <label className="flex items-center gap-2 max-md:min-h-11">
      <input
        type="checkbox"
        className="size-4"
        checked={checked}
        disabled={disabled}
        onChange={(event) => onChange(event.target.checked)}
      />
      <span>{label}</span>
    </label>
  )
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  const id = useId()
  return (
    <section className="space-y-2" aria-labelledby={id}>
      <h3 id={id} className="font-medium">
        {title}
      </h3>
      {children}
    </section>
  )
}

function OpenList({ view }: { view: AlertingView }) {
  if (view.open.length === 0) {
    return <p className="text-muted-foreground">Nothing is open right now.</p>
  }
  const critical = (severity: string) => (severity === 'critical' ? 0 : 1)
  const sorted = [...view.open].sort((a, b) => critical(a.severity) - critical(b.severity))

  return (
    <ul className="space-y-2">
      {sorted.map((o) => (
        <li key={`${o.kind} ${o.sentence}`} className="rounded-md border border-border p-2.5">
          <p className="break-words">
            <span
              className={o.severity === 'critical' ? 'font-medium text-destructive' : 'font-medium'}
            >
              {o.severity}
            </span>{' '}
            {o.sentence}
          </p>
          <p className="text-muted-foreground text-xs">
            {o.since ? `since ${formatDateTime(o.since)}, ` : ''}
            {view.dry_run
              ? 'not sent in a dry run'
              : o.announced
                ? 'already reported'
                : 'not reported yet'}
          </p>
        </li>
      ))}
    </ul>
  )
}

const TRANSITIONS: Record<string, string> = {
  attention: 'needs attention',
  worsened: 'got worse',
  recovered: 'fine again',
  baseline: 'already open',
}

const DELIVERIES: Record<string, string> = {
  pending: 'pending',
  delivered: 'delivered',
  failed: 'failed',
  'not-sent': 'not sent',
}

function Events({ view }: { view: AlertingView }) {
  const labels = new Map(view.kinds.map((k) => [k.kind, k.label]))
  return (
    <DataTable
      label="Recent events"
      rows={view.events}
      keyOf={(e) => e.id}
      empty="Alerts have recorded no event yet."
      columns={[
        {
          key: 'at',
          label: 'Time',
          render: (e) => <span className="text-xs tabular-nums">{formatDateTime(e.at)}</span>,
        },
        {
          key: 'kind',
          label: 'Kind',
          render: (e) => <span className="text-xs">{labels.get(e.kind) ?? '—'}</span>,
        },
        {
          key: 'transition',
          label: 'Change',
          render: (e) => (
            <span className="text-xs">{TRANSITIONS[e.transition] ?? e.transition}</span>
          ),
        },
        {
          key: 'sentence',
          label: 'What',
          role: 'identity',
          render: (e) => <span className="break-words text-xs">{e.sentence}</span>,
        },
        {
          key: 'delivery',
          label: 'Delivery',
          render: (e) => <span className="text-xs">{DELIVERIES[e.delivery] ?? e.delivery}</span>,
        },
      ]}
    />
  )
}

function attempts(n: number): string {
  return n === 1 ? '1 attempt' : `${n} attempts`
}

/** The sentence for a class of result. The status is a number and may be shown. */
function howItWent(kind: string, status: number): string {
  const code = status > 0 ? ` (status ${status})` : ''
  switch (kind) {
    case 'ok':
      return `Delivered${code}.`
    case 'timeout':
      return 'The address did not answer within 10 seconds.'
    case 'unreachable':
      return 'The address could not be reached.'
    case 'tls':
      return 'The address’s certificate is not trusted, or it does not speak TLS.'
    case 'refused-by-endpoint':
      return `The service refused the message${code}. Check the address.`
    case 'rate-limited':
      return `The service asks to be left alone for a while${code}.`
    case 'server-error':
      return `The service reports an error of its own${code}.`
    case 'redirect':
      return `The address redirects elsewhere${code}. Enter the final address.`
    case 'bad-address':
      return 'The stored address cannot be used.'
    case 'dry-run':
      return 'Not sent, because of the dry run.'
    default:
      return 'It did not get through.'
  }
}

/**
 * Whether a typed address would send its token in clear text over a network.
 * Only for the warning before saving; what is stored is judged by the server.
 */
function isPlainElsewhere(typed: string): boolean {
  let url: URL
  try {
    url = new URL(typed)
  } catch {
    return false
  }
  const loopback =
    url.hostname === 'localhost' || url.hostname === '[::1]' || /^127(\.\d+){3}$/.test(url.hostname)
  return url.protocol === 'http:' && !loopback
}
