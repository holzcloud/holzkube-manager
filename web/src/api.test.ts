// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { afterEach, describe, expect, it, vi } from 'vitest'
import { api, machineSchema, onSudoRequired, type SudoChallenge } from '@/api'

/**
 * The request pipeline's own tests, at the one place in the frontend that calls
 * fetch.
 *
 * What is under test here is the ceiling: every request carries one, it is
 * created fresh for each attempt, and a server that never answers ends as a
 * stated failure rather than as a promise that never settles.
 *
 * The fetch stub is the whole fixture. No server runs and no timer is advanced
 * beyond what a test needs -- the never-settling case asserts on the signal that
 * was handed to fetch rather than on waiting out a 150-second ceiling, which is
 * the difference between a test and an afternoon.
 */

afterEach(() => {
  vi.unstubAllGlobals()
  onSudoRequired(null)
})

/** A JSON response the pipeline reads as success. */
function ok(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
}

/**
 * A fetch that accepts the request and then says nothing, exactly as a throttled
 * upstream or a laptop that went to sleep does. It settles only when the signal
 * it was handed fires, and then with the `TimeoutError` the platform raises for
 * an `AbortSignal.timeout`.
 */
function neverAnswers(init: RequestInit): Promise<Response> {
  return new Promise<Response>((_resolve, reject) => {
    init.signal?.addEventListener('abort', () => {
      reject(new DOMException('The operation timed out.', 'TimeoutError'))
    })
  })
}

/** The 428 that opens the sudo prompt, in the shape the server sends it. */
function sudoRequired(): Response {
  return new Response(
    JSON.stringify({
      type: 'https://holzkube.example/problems/sudo.required',
      title: 'Confirm your password',
      status: 428,
      code: 'sudo.required',
      detail: 'This action needs a fresh password confirmation.',
    }),
    { status: 428, headers: { 'Content-Type': 'application/problem+json' } },
  )
}

describe('every request carries a ceiling', () => {
  it('hands fetch an abort signal on every call', async () => {
    const signals: Array<AbortSignal | null | undefined> = []
    vi.stubGlobal(
      'fetch',
      vi.fn((_path: string, init: RequestInit) => {
        signals.push(init.signal)
        return Promise.resolve(ok([]))
      }),
    )

    await api.schematics.list()

    expect(signals).toHaveLength(1)
    expect(signals[0]).toBeInstanceOf(AbortSignal)
  })

  /**
   * The ceiling has to be longer than the largest budget the server declares, or
   * it aborts while the server is still working and replaces a problem+json --
   * which says what went wrong upstream and whether retrying helps -- with a
   * generic network failure that says nothing.
   *
   * 130 seconds is `writeTimeout` in cmd/holzkube-managerd/main.go, the
   * outermost bound the server puts on producing any response at all. This
   * asserts the relation rather than the value, because the value is allowed to
   * move and the relation is not.
   */
  it("sets the ceiling above the server's outermost response bound", async () => {
    const ceiling = vi.spyOn(AbortSignal, 'timeout')
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(ok([]))),
    )

    await api.schematics.list()

    expect(ceiling).toHaveBeenCalledTimes(1)
    const call = ceiling.mock.calls[0]
    expect(call).toBeDefined()
    expect(call?.[0]).toBeGreaterThan(130_000)
    ceiling.mockRestore()
  })

  /**
   * The failure this case exists for is the one nothing else can see: a request
   * whose server accepts the connection and then says nothing. Without a ceiling
   * the returned promise never settles, so the caller's pending state never
   * clears and the operator reads a spinner that has no end and no error.
   *
   * The ceiling itself is 150 seconds and waiting it out would make this an
   * afternoon rather than a test. Fake timers cannot help: `AbortSignal.timeout`
   * is a platform primitive with its own clock, not a `setTimeout` vitest can
   * advance. So the *firing* is driven directly -- the signal handed to fetch is
   * one this test aborts -- and everything downstream of it is the production
   * path: fetch rejects with the `TimeoutError` the platform raises, and the
   * pipeline classifies and reports it.
   */
  it('rejects with the ceiling named when the server never answers', async () => {
    const controller = new AbortController()
    const ceiling = vi.spyOn(AbortSignal, 'timeout').mockReturnValue(controller.signal)
    vi.stubGlobal(
      'fetch',
      vi.fn((_path: string, init: RequestInit) => neverAnswers(init)),
    )

    const pending = api.schematics.list()
    controller.abort()

    await expect(pending).rejects.toThrow(/did not answer within \d+ seconds/i)
    ceiling.mockRestore()
  })

  /**
   * The message must not claim anything about the server's state. A request
   * given up on may have been received, acted on and answered into a socket
   * nobody is holding any more, and a sentence that says "the server failed"
   * would be asserting something this side cannot know.
   */
  it('does not dress the abort up as a server problem', async () => {
    const controller = new AbortController()
    const ceiling = vi.spyOn(AbortSignal, 'timeout').mockReturnValue(controller.signal)
    vi.stubGlobal(
      'fetch',
      vi.fn((_path: string, init: RequestInit) => neverAnswers(init)),
    )

    const pending = api.schematics.list().then(
      () => null,
      (cause: unknown) => cause,
    )
    controller.abort()
    const cause = await pending

    expect(cause).toBeInstanceOf(Error)
    const message = (cause as Error).message
    expect(message).toMatch(/given up on/i)
    expect(message).toMatch(/may or may not have been carried out/i)
    // Not a ProblemError: there was no response to read, so there is no problem
    // document and nothing to put words into the server's mouth with.
    expect(cause).not.toHaveProperty('problem')
    ceiling.mockRestore()
  })

  /**
   * The sudo replay is the reason the signal cannot live in `init`.
   *
   * `init` is built once and reused so the replayed request is byte for byte the
   * one that was refused. An `AbortSignal.timeout` starts counting when it is
   * created, so a signal stored there would reach the replay partly spent -- or
   * already fired, after an operator who took their time at the password prompt
   * -- and abort a request that had not started.
   */
  it('gives the sudo replay a fresh ceiling rather than the remainder of the first', async () => {
    const signals: Array<AbortSignal | null | undefined> = []
    let call = 0
    vi.stubGlobal(
      'fetch',
      vi.fn((_path: string, init: RequestInit) => {
        signals.push(init.signal)
        call += 1
        return Promise.resolve(call === 1 ? sudoRequired() : ok({}))
      }),
    )
    onSudoRequired((challenge: SudoChallenge) => {
      challenge.settle(true)
    })

    await api.schematics.remove('a'.repeat(64))

    expect(signals).toHaveLength(2)
    expect(signals[0]).toBeInstanceOf(AbortSignal)
    expect(signals[1]).toBeInstanceOf(AbortSignal)
    expect(signals[1]).not.toBe(signals[0])
  })
})

/**
 * A server that has not been upgraded yet is a server whose machines carry no
 * `watch` object, and the browser is upgraded first about as often as it is
 * upgraded last. A schema that required the field would turn the whole fleet
 * list into a parse error rather than into a list with the live-update
 * indicator missing -- which is the one part of it nobody would miss.
 */
describe('the machine schema tolerates a server that does not know about watches', () => {
  const withoutWatch = {
    id: 'm1',
    role: 'controlplane',
    stage: 'watching',
    adopted_at: '2026-09-12T00:00:00Z',
    hostname: { value: 'cp-1', level: 'none', available: true },
    addr: { value: '10.0.0.1', level: 'none', available: true },
    talos_version: { value: 'v1.13.0', level: 'node', available: true },
    kubernetes_version: { value: 'v1.34.0', level: 'k8s', available: true },
    schematic_id: { value: '', level: 'node', available: true },
    manufacturer: { value: '', level: 'node', available: true },
    product_name: { value: '', level: 'node', available: true },
    serial_number: { value: '', level: 'node', available: true },
    memory_mib: { value: 0, level: 'node', available: true },
    cpus: { value: [], level: 'node', available: true },
    disks: { value: [], level: 'node', available: true },
    interfaces: { value: [], level: 'node', available: true },
    services: { value: [], level: 'node', available: true },
    etcd_member: { value: false, level: 'etcd', available: true },
    compatibility: {
      value: { known: true, supported: true, headroom_minors: 1, sentence: '' },
      level: 'node',
      available: true,
    },
  }

  it('defaults the watch to "not live" rather than refusing the payload', () => {
    const m = machineSchema.parse(withoutWatch)

    expect(m.watch.live).toBe(false)
    expect(m.watch.restarts).toBe(0)
    // And the absence says nothing, which is right: a server that does not
    // report watches is not a server whose watches are broken.
    expect(m.watch.reason).toBe('')
  })

  it('keeps a watch the server did report', () => {
    const m = machineSchema.parse({
      ...withoutWatch,
      watch: {
        live: false,
        since: '2026-09-12T10:00:00Z',
        reason: 'the node could not be reached',
        restarts: 3,
      },
    })

    expect(m.watch.reason).toBe('the node could not be reached')
    expect(m.watch.restarts).toBe(3)
  })
})

/**
 * What the sudo prompt says it is about.
 *
 * Every destructive route is named in English rather than shown as a path, and
 * `ACTION_LABELS` is where that naming lives. The table is matched against the
 * path, and the danger in a table like it is not a missing entry --
 * a route nobody named still prompts, just generically -- but an entry that
 * claims more than its route: the operator is then told, confidently, that they
 * are confirming something other than what they are about to do.
 *
 * The third entry nearly shipped as the prefix `/api/v1/clusters/`, which
 * claims every route under it. Deleting a cluster would have asked the operator
 * to confirm a certificate renewal. The last test here is that fault, put where
 * a guard can see it.
 *
 * Nothing is settled with `true`: a refused challenge is enough to read the
 * label off, and it keeps these tests away from response fixtures they do not
 * care about.
 */
describe('the sudo prompt names the action it is asking about', () => {
  /** Runs one destructive call into a 428 and returns the challenge it raised. */
  async function challengeRaisedBy(call: () => Promise<unknown>): Promise<SudoChallenge> {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => sudoRequired()),
    )
    let raised: SudoChallenge | null = null
    onSudoRequired((challenge: SudoChallenge) => {
      raised = challenge
      challenge.settle(false)
    })

    await expect(call()).rejects.toMatchObject({ code: 'sudo.required' })

    if (raised === null) {
      throw new Error('the 428 did not raise a sudo challenge')
    }
    return raised
  }

  it('names a password change', async () => {
    const challenge = await challengeRaisedBy(() =>
      api.changePassword('old-password-1', 'new-password-1'),
    )
    expect(challenge.action).toBe('Change the operator password')
    // Nothing overrides the dialog's general reason, which is true of this one.
    expect(challenge.because).toBeUndefined()
  })

  it('names a schematic deletion, and only for the one schematic in the path', async () => {
    const challenge = await challengeRaisedBy(() => api.schematics.remove('a'.repeat(64)))
    expect(challenge.action).toBe('Delete this schematic')
  })

  /**
   * Renewal is the reason `because` exists: it is the one destructive route
   * where "cannot simply be undone" is false. The server proves the new
   * certificate against a node before it replaces the one in use, so a failure
   * changes nothing -- and telling an operator something false about what they
   * are about to do is worse than telling them nothing.
   */
  it('names a certificate renewal, and says why that one is asking', async () => {
    const challenge = await challengeRaisedBy(() => api.certificate.renew('c1'))
    expect(challenge.action).toBe('Renew this cluster’s certificate')
    expect(challenge.because).toContain('Nothing is lost if it fails')
    expect(challenge.because).not.toContain('cannot simply be undone')
  })

  it('does not call deleting a cluster a certificate renewal', async () => {
    const challenge = await challengeRaisedBy(() => api.clusters.forget('c1'))

    // The lesson this pins is the anchored pattern: the first draft matched the
    // prefix /api/v1/clusters/ and so claimed every route under it, which would
    // have asked an operator to confirm a CERTIFICATE RENEWAL while forgetting
    // their cluster. Both routes have a label of their own now, and the
    // distinction is the whole point of the entry above.
    expect(challenge.action).not.toContain('certificate')
    expect(challenge.action).toBe('Forget this cluster')
    expect(challenge.because).toBeUndefined()
  })

  it('names forgetting a machine, which is where the operator met this', async () => {
    const challenge = await challengeRaisedBy(() => api.machines.forget('holzkube-01'))

    // It used to fall through to "This destructive action" -- true, and it tells
    // somebody nothing about the thing they are being asked to confirm. That is
    // what they saw, twice, on the machine they were trying to remove.
    expect(challenge.action).toBe('Forget this machine')
  })

  it('names unlinking single sign-on', async () => {
    const challenge = await challengeRaisedBy(() => api.users.unlinkIdentity('u1'))
    expect(challenge.action).toBe('Unlink single sign-on for this account')
  })

  /**
   * Confirming a drift writes only local state and changes nothing on the node,
   * so the reason says that -- and says what it does do, which is overwrite the
   * last known configuration and switch the warning banner off.
   */
  it('names confirming a configuration as the new baseline, and says what it does', async () => {
    const challenge = await challengeRaisedBy(() => api.configDrift.confirm('m-1', 'ab'.repeat(32)))
    expect(challenge.action).toBe('Confirm this configuration as the new baseline')
    expect(challenge.because).toContain('last known configuration')
    expect(challenge.because).toContain('nothing on the node')
  })
})

/**
 * What may be carried across the identity-provider round trip (2026-09-20).
 *
 * The sign-in trip unloads the page, so the request waiting behind the sudo
 * dialog cannot survive it. So the challenge carries a method and
 * a path so the banner afterwards can run the action with one press, instead of
 * sending the operator to find the button again.
 *
 * THE LINE THAT MATTERS is that a request with a BODY is never offered that way.
 * The password change is gated by the same sudo window, and its body is the
 * password -- carrying it would mean putting a password into sessionStorage.
 * This decision is made here, in the pipeline, and nowhere else.
 */
describe('what the sudo challenge may carry', () => {
  function challengeFrom(run: () => Promise<unknown>): Promise<SudoChallenge> {
    return new Promise<SudoChallenge>((resolve) => {
      onSudoRequired((challenge) => {
        resolve(challenge)
        // Refused, so the pipeline stops here: this test is about what the
        // dialog was told, not about the replay.
        challenge.settle(false)
      })
      void run().catch(() => {})
    })
  }

  it('offers a replay for a request with no body', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(sudoRequired())),
    )

    const challenge = await challengeFrom(() => api.machines.forget('holzkube-01'))

    expect(challenge.replay).toEqual({
      method: 'DELETE',
      path: '/api/v1/machines/holzkube-01',
    })
  })

  it('offers none for a request that has one, because that body may be a password', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(sudoRequired())),
    )

    const challenge = await challengeFrom(() => api.changePassword('the-old-one', 'the-new-one'))

    expect(challenge.replay).toBeUndefined()
  })
})

/**
 * The apply carries the digest of the plan it was made from (the version check
 * between plan and apply).
 *
 * The client cannot leave it out -- `baseDigest` is a required parameter, so a
 * call without it does not type-check -- and this holds the other half: what it
 * is called in the body, which is the field the server's check reads.
 */
describe('the configuration apply', () => {
  it('sends the digest of the plan as base_digest, beside the patch and the mode', async () => {
    const bodies: unknown[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn((_path: string, init: RequestInit) => {
        bodies.push(JSON.parse(String(init.body)))
        return Promise.resolve(ok({ mode: 'NO_REBOOT', details: '' }))
      }),
    )

    await api.config.apply('m-1', ['p'], 'no-reboot', 'c-1', 'ab'.repeat(32))

    expect(bodies).toEqual([
      {
        patches: ['p'],
        patch_ids: [],
        mode: 'no-reboot',
        cluster: 'c-1',
        base_digest: 'ab'.repeat(32),
      },
    ])
  })
})
