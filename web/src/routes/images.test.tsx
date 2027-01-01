// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { FactoryExtension, FactoryVersions, Schematic, SchematicWarning } from '@/api'
import {
  onSudoRequired,
  type SudoChallenge,
  WARNING_INSTALLER_REPO_FALLBACK_UNVERIFIED,
} from '@/api'
import { CODE_UPSTREAM_FACTORY_REJECTED, CODE_UPSTREAM_FACTORY_UNAVAILABLE } from '@/lib/problem'
import { recordDuration } from '@/lib/waiting'
import { problemType } from '@/test/problem-fixtures'
import {
  ARCH_STORAGE_KEY,
  ASSETS_WAIT_SECONDS,
  COPY_FEEDBACK_MS,
  CREATE_WAIT_SECONDS,
  hasControlCharacter,
  ImagesView,
} from './images'

/**
 * The Images screen as executed tests: the extension catalog, the live warning
 * while authoring, and the version picker. The client is faked at the
 * global fetch; no server runs.
 *
 * Two of the cases here are the whole reason this screen was planned rather
 * than left to a placeholder. The version fixture ends in a release candidate,
 * because "newest" and "last" are different answers about the upstream list and
 * a picker that takes the last element preselects a prerelease. And the extension
 * control is checked for what it *cannot* do -- accept a name that did not come
 * out of the catalog -- since that is what "kein Freitextfeld" means.
 */

vi.mock('@/routes/__root', () => ({
  authenticatedRoute: { addChildren: () => undefined },
}))

/**
 * Ascending, ending in a release candidate, exactly as the Factory serves it.
 * `newest_stable` is the server's own comparison and is deliberately not the
 * last element of anything here.
 */
function versionsFixture(overrides: Partial<FactoryVersions> = {}): FactoryVersions {
  return {
    stable: ['v1.12.0', 'v1.13.8', 'v1.13.9'],
    prerelease: ['v1.14.0-rc.1', 'v1.14.0-rc.2'],
    newest_stable: 'v1.13.9',
    broken: {},
    ...overrides,
  }
}

function extension(name: string, description = ''): FactoryExtension {
  return { name, ref: `${name}:v1`, digest: `sha256:${name}`, author: 'siderolabs', description }
}

/** The extension catalog per version. A version with no entry answers empty. */
type Catalog = Record<string, FactoryExtension[]>

const DEFAULT_CATALOG: Catalog = {
  'v1.13.9': [
    extension('siderolabs/intel-ucode', 'Intel CPU microcode'),
    extension('siderolabs/gvisor', 'gVisor container runtime'),
  ],
  'v1.13.8': [extension('siderolabs/intel-ucode', 'Intel CPU microcode')],
  'v1.12.0': [extension('siderolabs/intel-ucode', 'Intel CPU microcode')],
}

function schematicFixture(overrides: Partial<Schematic> = {}): Schematic {
  return {
    id: 'a'.repeat(64),
    cluster: '',
    name: 'workers',
    talos_version: 'v1.13.9',
    canonical: 'customization: {}\n',
    extensions: [],
    kernel_args: [],
    meta: [],
    usable: true,
    probed_at: '2026-08-29T10:00:00Z',
    probe_reason: '',
    arch: 'amd64',
    created_at: '2026-08-29T10:00:00Z',
    rev: 1,
    ...overrides,
  }
}

/**
 * A cluster as GET /api/v1/clusters serves it, with only the fields this screen
 * reads filled in as anything but a zero value.
 *
 * Spelled out rather than built from a shared factory because clusterSchema has
 * no defaults for most of these: a fixture missing one is a parse error, which
 * on this screen shows up as the cluster select being empty and nothing saying
 * why.
 */
function clusterFixture(id: string, name: string) {
  return {
    id,
    name,
    origin: 'adopted',
    endpoint: 'https://10.0.0.10:6443',
    locked: false,
    created_at: '2026-08-29T10:00:00Z',
    client_cert_not_after: '2027-08-29T10:00:00Z',
    client_cert_days_left: 350,
    certificate_warning: '',
    certificate_urgency: 'none',
    nodes: 3,
    control_plane: 1,
    workers: 2,
    healthy: 3,
    degraded: 0,
    down: 0,
    checking: 0,
  }
}

interface StubOptions {
  versions?: FactoryVersions
  /** What GET /api/v1/clusters answers with. Empty is the default. */
  clusters?: Array<ReturnType<typeof clusterFixture>>
  catalog?: Catalog
  /** The 201 body for POST /api/v1/schematics, minus the warnings. */
  created?: Schematic
  /** What GET /api/v1/schematics answers with. */
  saved?: Schematic[]
  /**
   * Warnings the assets route answers with. They are about *this resolution* —
   * how the installer repository name was obtained — rather than about the
   * schematic, so they are a property of the answer and not of the record.
   */
  assetWarnings?: SchematicWarning[]
  /**
   * The unresolved-installer outcome: a `200` whose four registry-free
   * references are present and whose `installer` is null, carrying the code and
   * detail of the problem the route would otherwise have answered with.
   *
   * A separate option rather than an override of `assetWarnings`, because the
   * two are different statements. A warning is about a reference that exists;
   * this is about one that does not.
   */
  installerError?: { code: string; detail: string }
  /**
   * Requests whose path matches are answered with this problem instead.
   *
   * `method` narrows it to one verb. It exists because `/api/v1/schematics` is
   * both the create route and the saved-list route: a failure keyed on the path
   * alone would also break the list, and the case this narrowing is for --
   * a create that failed still refetching the list -- would be unobservable.
   */
  fail?: { path: string; status: number; body: unknown; method?: string }
  /**
   * DELETE answers 428 until the sudo window is granted, which is what the
   * server does for a Destructive route. Nothing in this file grants it.
   */
  sudoRequired?: boolean
  /**
   * Requests whose path starts with `path` are held until `release` resolves.
   *
   * It exists for the two waiting states. Every other case here answers
   * instantly, which is right for them and makes a pending state
   * unobservable -- the screen passes through it faster than a query can be
   * asked about it.
   */
  hold?: { path: string; method?: string; release: Promise<void> }
}

/**
 * The asset references, derived from the query the way the server derives them.
 * Deriving rather than hardcoding is the point of the architecture and
 * secure-boot cases: an assertion against a fixed string would pass just as
 * happily if the screen never sent the parameter at all.
 */
function assetsFor(
  id: string,
  arch: string,
  version: string,
  secureboot: boolean,
  warnings: SchematicWarning[] = [],
  installerError?: { code: string; detail: string },
) {
  const segment = `metal-${arch}${secureboot ? '-secureboot' : ''}`
  // The installer repository name carries the SecureBoot selection too, because
  // that is the only thing that selects it — the server is SecureBoot-aware
  // here, and a stub that kept handing back the ordinary name
  // would be telling a different story than the server does.
  const installerRepo = `metal-installer${secureboot ? '-secureboot' : ''}`
  const references = {
    iso: `https://factory.talos.dev/image/${id}/${version}/${segment}.iso`,
    pxe: `https://factory.talos.dev/pxe/${id}/${version}/${segment}`,
    disk_image: `https://factory.talos.dev/image/${id}/${version}/${segment}.raw.zst`,
    cmdline: `https://factory.talos.dev/image/${id}/${version}/cmdline-${segment}`,
  }
  // The four references are unchanged in the unresolved case, and that is the
  // point of the outcome rather than an incidental property of the stub: they
  // are functions of the request and never touched the registry, so a stub that
  // dropped them here would be reproducing the bug instead of the server.
  if (installerError !== undefined) {
    return { ...references, installer: null, installer_error: installerError, warnings }
  }
  return {
    ...references,
    installer: `factory.talos.dev/${installerRepo}/${id}:${version}`,
    warnings,
  }
}

/**
 * Routes by URL rather than by call order: this screen fires the version and
 * catalog queries concurrently, so a queue keyed on order would assert the
 * scheduler rather than the code.
 */
function stubFactory(options: StubOptions = {}) {
  const versions = options.versions ?? versionsFixture()
  const catalog = options.catalog ?? DEFAULT_CATALOG

  const fetchMock = vi.fn(async (input: string, init?: RequestInit) => {
    const url = new URL(String(input), 'https://127.0.0.1:8443')
    const method = init?.method ?? 'GET'

    const json = (body: unknown, status = 200) =>
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      })

    if (
      options.hold !== undefined &&
      url.pathname.startsWith(options.hold.path) &&
      method === (options.hold.method ?? 'GET')
    ) {
      await options.hold.release
    }

    if (
      options.fail !== undefined &&
      url.pathname.startsWith(options.fail.path) &&
      (options.fail.method === undefined || options.fail.method === method)
    ) {
      return new Response(JSON.stringify(options.fail.body), {
        status: options.fail.status,
        headers: { 'Content-Type': 'application/problem+json' },
      })
    }

    if (url.pathname === '/api/v1/clusters' && method === 'GET') {
      return json({ clusters: options.clusters ?? [] })
    }
    if (url.pathname === '/api/v1/factory/versions') {
      return json(versions)
    }
    if (url.pathname === '/api/v1/factory/extensions') {
      const version = url.searchParams.get('version') ?? ''
      return json({ version, extensions: catalog[version] ?? [] })
    }
    if (url.pathname === '/api/v1/schematics' && method === 'POST') {
      const body = JSON.parse(String(init?.body)) as {
        name: string
        cluster: string
        talos_version: string
      }
      const record = options.created ?? schematicFixture()
      return json(
        {
          ...record,
          name: body.name,
          cluster: body.cluster,
          talos_version: body.talos_version,
          warnings: [],
        },
        201,
      )
    }
    if (url.pathname === '/api/v1/schematics' && method === 'GET') {
      return json(options.saved ?? [])
    }

    const assetMatch = url.pathname.match(/^\/api\/v1\/schematics\/([^/]+)\/assets$/)
    if (assetMatch !== null && assetMatch[1] !== undefined) {
      const id = assetMatch[1]
      const record = (options.saved ?? []).find((each) => each.id === id)
      return json(
        assetsFor(
          id,
          url.searchParams.get('arch') ?? '',
          url.searchParams.get('version') ?? record?.talos_version ?? 'v1.13.9',
          url.searchParams.get('secureboot') === 'true',
          options.assetWarnings ?? [],
          options.installerError,
        ),
      )
    }

    const idMatch = url.pathname.match(/^\/api\/v1\/schematics\/([^/]+)$/)
    if (idMatch !== null && idMatch[1] !== undefined) {
      if (method === 'DELETE') {
        if (options.sudoRequired === true) {
          return new Response(
            JSON.stringify({
              type: problemType('sudo'),
              title: 'Re-authentication required',
              status: 428,
              detail: 'This action is destructive.',
              code: 'sudo.required',
            }),
            { status: 428, headers: { 'Content-Type': 'application/problem+json' } },
          )
        }
        return new Response(null, { status: 204 })
      }
      const record = (options.saved ?? []).find((each) => each.id === idMatch[1])
      return record === undefined
        ? json({ type: 'about:blank', title: 'no such schematic' }, 404)
        : json(record)
    }

    return json({ type: 'about:blank', title: 'unrouted in this test' }, 500)
  })

  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

function bodiesPostedTo(fetchMock: { mock: { calls: unknown[][] } }, path: string): unknown[] {
  return fetchMock.mock.calls
    .filter((call) => {
      const init = call[1] as RequestInit | undefined
      return String(call[0]) === path && (init?.method ?? 'GET') === 'POST'
    })
    .map((call) => JSON.parse(String((call[1] as RequestInit).body)))
}

/** How many times the saved-schematics list itself was fetched. */
function listFetchCount(fetchMock: { mock: { calls: unknown[][] } }): number {
  return fetchMock.mock.calls.filter((call) => {
    const init = call[1] as RequestInit | undefined
    return String(call[0]) === '/api/v1/schematics' && (init?.method ?? 'GET') === 'GET'
  }).length
}

function renderImages() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  })
  return render(
    <QueryClientProvider client={client}>
      <ImagesView />
    </QueryClientProvider>,
  )
}

/** Waits for the extension catalog for the default version to be on screen. */
async function catalogLoaded() {
  return within(await screen.findByRole('group', { name: 'System extensions' }))
}

describe('ImagesView — the authoring half', () => {
  beforeEach(() => {
    vi.stubGlobal('scrollTo', vi.fn())
  })

  it('defaults to the newest stable version, not the last element of the upstream list', async () => {
    stubFactory()

    renderImages()

    const picker = await screen.findByRole('combobox', { name: 'Talos version' })
    await waitFor(() => expect(picker).toHaveTextContent('v1.13.9'))
    // The upstream list ends here; preselecting it is the documented trap.
    expect(picker).not.toHaveTextContent('v1.14.0-rc.2')
  })

  it('hides prereleases until they are explicitly asked for', async () => {
    stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.click(screen.getByRole('combobox', { name: 'Talos version' }))
    expect(screen.queryByRole('option', { name: /v1\.14\.0-rc\.1/ })).not.toBeInTheDocument()
    await user.keyboard('{Escape}')

    await user.click(screen.getByRole('checkbox', { name: /Show pre-release versions/ }))
    await user.click(screen.getByRole('combobox', { name: 'Talos version' }))
    expect(await screen.findByRole('option', { name: /v1\.14\.0-rc\.1/ })).toBeInTheDocument()
  })

  it('renders a broken version disabled and says why it is listed', async () => {
    stubFactory({
      versions: versionsFixture({
        broken: { 'v1.12.0': 'metal-installer does not resolve for this version' },
      }),
    })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.click(screen.getByRole('combobox', { name: 'Talos version' }))

    const broken = await screen.findByRole('option', { name: /v1\.12\.0/ })
    expect(broken).toHaveAttribute('aria-disabled', 'true')
    expect(broken).toHaveTextContent('metal-installer does not resolve for this version')
  })

  it('offers extensions only from the catalog and has no field to type one into', async () => {
    stubFactory()

    renderImages()
    const picker = await catalogLoaded()

    const offered = picker.getAllByRole('checkbox').map((box) => box.closest('label')?.textContent)
    expect(offered).toHaveLength(2)
    expect(offered?.[0]).toContain('siderolabs/intel-ucode')
    expect(offered?.[1]).toContain('siderolabs/gvisor')

    // The catalog is the only source of an extension name, so the
    // picker contains no textbox an unvalidated name could be typed into.
    expect(picker.queryAllByRole('textbox')).toHaveLength(0)
    expect(picker.queryAllByRole('combobox')).toHaveLength(0)
  })

  it('sends only names that came out of the fetched catalog', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    const picker = await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'workers')
    await user.click(picker.getByRole('checkbox', { name: /siderolabs\/gvisor/ }))
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    await waitFor(() => expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(1))

    const [body] = bodiesPostedTo(fetchMock, '/api/v1/schematics') as [
      { extensions: string[]; talos_version: string },
    ]
    const catalogNames = DEFAULT_CATALOG['v1.13.9']?.map((each) => each.name) ?? []
    expect(body.extensions).toEqual(['siderolabs/gvisor'])
    for (const sent of body.extensions) {
      expect(catalogNames).toContain(sent)
    }
    expect(body.talos_version).toBe('v1.13.9')
  })

  it('reports by name an extension the new version does not have, rather than carrying it over', async () => {
    stubFactory()
    const user = userEvent.setup()

    renderImages()
    const picker = await catalogLoaded()

    await user.click(picker.getByRole('checkbox', { name: /siderolabs\/gvisor/ }))

    await user.click(screen.getByRole('combobox', { name: 'Talos version' }))
    await user.click(await screen.findByRole('option', { name: /v1\.13\.8/ }))

    const report = await screen.findByText(/Removed from the selection/)
    expect(report).toHaveTextContent('siderolabs/gvisor')

    const after = await catalogLoaded()
    expect(after.getByRole('checkbox', { name: /siderolabs\/intel-ucode/ })).not.toBeChecked()
  })

  it('warns about kernel arguments while they are being typed, before any create request', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    expect(screen.queryByRole('alert', { name: 'Schematic warnings' })).not.toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Add kernel argument' }))
    await user.type(screen.getByLabelText('Kernel argument 1'), 'console=ttyS0')

    const warning = await screen.findByRole('alert', { name: 'Schematic warnings' })
    expect(warning).toHaveTextContent('schematic.installer-ignores-kernel-args')
    expect(warning).toMatchTextContent(/installer and initramfs images honour system extensions/)

    // The warning fires while authoring: it is on screen and nothing has been
    // created. A warning that only arrives with the 201 arrives too late.
    expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(0)
  })

  it('warns about META values while they are being typed', async () => {
    stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.click(screen.getByRole('button', { name: 'Add META value' }))
    await user.type(screen.getByLabelText('META value 1'), 'something')

    const warning = await screen.findByRole('alert', { name: 'Schematic warnings' })
    expect(warning).toHaveTextContent('schematic.installer-ignores-meta')
  })

  it('stays quiet about a row that has just been added and holds nothing', async () => {
    // The live panel predicts on what submit would send, which drops blank
    // rows. predictWarnings itself asks the server's question -- is there an
    // entry -- so the filtering has to happen here or adding a row would warn
    // about a value nobody has typed yet.
    stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.click(screen.getByRole('button', { name: 'Add kernel argument' }))
    await user.click(screen.getByRole('button', { name: 'Add META value' }))

    expect(await screen.findByLabelText('Kernel argument 1')).toHaveValue('')
    expect(screen.queryByRole('alert', { name: 'Schematic warnings' })).not.toBeInTheDocument()
  })

  /**
   * The client half of refusing control characters. The server refuses these values in its own
   * canonical serialiser before anything crosses the network, so a value that
   * reaches the request can only ever come back as an error. Refusing it here
   * means the operator is told which row is wrong while they are still looking
   * at it, and the server's 400 is a backstop rather than the first line of
   * defence.
   *
   * userEvent.type cannot produce a control character -- it models keystrokes,
   * and there is no key for U+0007. fireEvent.change sets the value the way a
   * paste does, which is how such a character actually arrives in a form.
   */
  it('refuses a kernel argument carrying a control character before any request', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'bell')
    await user.click(screen.getByRole('button', { name: 'Add kernel argument' }))
    fireEvent.change(screen.getByLabelText('Kernel argument 1'), {
      target: { value: 'console=ttyS0\u0007' },
    })

    const alert = await screen.findByRole('alert', { name: 'Kernel argument 1 is not usable' })
    expect(alert).toMatchTextContent(/control character/i)
    expect(screen.getByRole('button', { name: 'Create schematic' })).toBeDisabled()

    // The button being disabled is not the claim; the claim is that nothing was
    // sent. A submit path that bypassed the button would still be caught here.
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))
    expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(0)
  })

  it('re-enables Create once the control character is removed', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'bell')
    await user.click(screen.getByRole('button', { name: 'Add kernel argument' }))
    const row = screen.getByLabelText('Kernel argument 1')
    fireEvent.change(row, { target: { value: 'console=ttyS0\u0007' } })

    await screen.findByRole('alert', { name: 'Kernel argument 1 is not usable' })

    fireEvent.change(row, { target: { value: 'console=ttyS0' } })

    await waitFor(() =>
      expect(
        screen.queryByRole('alert', { name: 'Kernel argument 1 is not usable' }),
      ).not.toBeInTheDocument(),
    )
    expect(screen.getByRole('button', { name: 'Create schematic' })).toBeEnabled()

    await user.click(screen.getByRole('button', { name: 'Create schematic' }))
    await waitFor(() => expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(1))
  })

  it('refuses a META value carrying a control character before any request', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'bell')
    await user.click(screen.getByRole('button', { name: 'Add META value' }))
    fireEvent.change(screen.getByLabelText('META value 1'), {
      target: { value: 'something\u0007' },
    })

    const alert = await screen.findByRole('alert', { name: 'META value 1 is not usable' })
    expect(alert).toMatchTextContent(/control character/i)
    expect(screen.getByRole('button', { name: 'Create schematic' })).toBeDisabled()
    expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(0)
  })

  /**
   * META slot 0 is the machine UUID override, which is the one slot nobody
   * picks by accident -- and it is exactly where `Number('')` sends a row whose
   * key field has been cleared. The form said nothing, the request carried
   * `key: 0`, and the schematic claimed an override the operator had not asked
   * for.
   */
  it('refuses a cleared META key rather than sending slot 0', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'cleared-key')
    await user.click(screen.getByRole('button', { name: 'Add META value' }))
    await user.type(screen.getByLabelText('META value 1'), 'something')
    fireEvent.change(screen.getByLabelText('META key 1'), { target: { value: '' } })

    const alert = await screen.findByRole('alert', { name: 'META key 1 is not usable' })
    expect(alert).toMatchTextContent(/0 to 255/)
    expect(screen.getByRole('button', { name: 'Create schematic' })).toBeDisabled()
    expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(0)
  })

  it('refuses a META key past 255 here rather than letting the server explain it', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'wide-key')
    await user.click(screen.getByRole('button', { name: 'Add META value' }))
    await user.type(screen.getByLabelText('META value 1'), 'something')
    fireEvent.change(screen.getByLabelText('META key 1'), { target: { value: '300' } })

    expect(
      await screen.findByRole('alert', { name: 'META key 1 is not usable' }),
    ).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Create schematic' })).toBeDisabled()
    expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(0)
  })

  it('sends a valid META key as a number', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'good-key')
    await user.click(screen.getByRole('button', { name: 'Add META value' }))
    await user.type(screen.getByLabelText('META value 1'), 'something')
    fireEvent.change(screen.getByLabelText('META key 1'), { target: { value: '12' } })

    expect(screen.queryByRole('alert', { name: 'META key 1 is not usable' })).toBeNull()
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    await waitFor(() => expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(1))
    const bodies = bodiesPostedTo(fetchMock, '/api/v1/schematics') as { meta: unknown }[]
    expect(bodies[0]?.meta).toEqual([{ key: 12, value: 'something' }])
  })

  /**
   * The other half of the same defect: the create error once stayed on
   * screen through subsequent unrelated interactions, so an operator editing
   * the form was reading a sentence about a request they had already replaced.
   */
  it('clears a create error as soon as the form it belongs to changes', async () => {
    stubFactory({
      fail: {
        path: '/api/v1/schematics',
        status: 502,
        body: {
          type: problemType('upstream'),
          title: 'The Image Factory did not answer usably.',
          status: 502,
          detail: 'The Image Factory did not answer usably: creating the schematic.',
          code: 'upstream.factory-unavailable',
        },
      },
    })
    const user = userEvent.setup()

    renderImages()

    await user.type(screen.getByLabelText('Name'), 'workers')
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    const failure = await screen.findByRole('alert', { name: 'Create failed' })
    expect(failure).toBeInTheDocument()

    await user.type(screen.getByLabelText('Name'), '-2')

    await waitFor(() =>
      expect(screen.queryByRole('alert', { name: 'Create failed' })).not.toBeInTheDocument(),
    )
  })

  /**
   * The refusal set, in both directions and one case per measured class.
   *
   * The Go-side drift guard (`internal/imagefactory/guard_drift_test.go`) is
   * what makes this set equal to the server's; this is the readable statement
   * of what that set *is*, in the vocabulary of the classes the live
   * differential measured.
   *
   * The accepted half is the part nobody writes and the part that matters
   * most. A client that refuses a value the API takes is a false refusal an
   * operator cannot work around, and three of the nine codepoints a hand test
   * named turned out to round-trip: U+00A0, U+200B and U+202E are accepted
   * here because `factory.talos.dev` carries them.
   */
  it('refuses exactly the classes the server refuses', () => {
    const refused: [string, string][] = [
      ['NUL', 'a\u0000b'],
      ['tab', 'a\tb'],
      ['newline', 'a\nb'],
      ['U+001F, the top of C0', 'a\u001fb'],
      ['DEL', 'a\u007fb'],
      ['U+0080, the bottom of C1', 'a\u0080b'],
      ['U+0085, the C1 next line the Factory folds', 'a\u0085b'],
      ['U+009F, the top of C1', 'a\u009fb'],
      ['U+2028, the line separator a hand test once slipped through', 'a\u2028b'],
      ['U+2029, the paragraph separator', 'a\u2029b'],
      ['U+FEFF, the byte order mark', 'a\ufeffb'],
      ['U+FFFE, above the printable ceiling', 'a\ufffeb'],
      ['an emoji, which the Factory escapes rather than writes', 'a\ud83d\ude00b'],
      ['a lone high surrogate', 'a\ud800b'],
      ['a lone low surrogate', 'a\udfffb'],
    ]
    for (const [label, value] of refused) {
      expect(hasControlCharacter(value), label).toBe(true)
    }

    const accepted: [string, string][] = [
      ['an ordinary kernel argument', 'console=ttyS0'],
      ['the empty string', ''],
      ['non-ASCII letters', 'ümlaut — dash 中文'],
      ['U+00A0, which closes the C1 range at the top', 'a\u00a0b'],
      ['U+200B, measured as round-tripping', 'a\u200bb'],
      ['U+202E, the override, measured as round-tripping', 'a\u202eb'],
      ['U+FDD0, a non-character below the ceiling', 'a\ufdd0b'],
      ['U+FFFD itself, which fixes the boundary exactly', 'a\ufffdb'],
    ]
    for (const [label, value] of accepted) {
      expect(hasControlCharacter(value), label).toBe(false)
    }
  })

  /**
   * The client half for `name`. It reaches the same server-side guard as
   * `kernel_args` and `meta` now, and the argument for refusing at the input
   * applies to it identically: an operator should be told which field is wrong
   * while they are still looking at it.
   */
  it('refuses a name carrying a refused character before any request', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    // A right-to-left override is accepted; the NUL beside it is not. This is
    // the pair a hand test posted, which answered 201.
    fireEvent.change(screen.getByLabelText('Name'), {
      target: { value: 'pwn\u0000NUL\u202eRLO' },
    })

    const alert = await screen.findByRole('alert', { name: 'Name is not usable' })
    expect(alert).toMatchTextContent(/control character/i)
    expect(screen.getByRole('button', { name: 'Create schematic' })).toBeDisabled()

    await user.click(screen.getByRole('button', { name: 'Create schematic' }))
    expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(0)
  })

  it('accepts a name the server accepts, override and all', async () => {
    const fetchMock = stubFactory()
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    // Every one of these round-trips through the Factory, so refusing them
    // here would block an operator from a name the API would have stored.
    fireEvent.change(screen.getByLabelText('Name'), {
      target: { value: 'Arbeiter äöü 中文 \u200b\u202e' },
    })

    expect(screen.queryByRole('alert', { name: 'Name is not usable' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Create schematic' })).toBeEnabled()

    await user.click(screen.getByRole('button', { name: 'Create schematic' }))
    await waitFor(() => expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(1))
  })

  it('keeps "created" and "usable" apart on the create result', async () => {
    stubFactory({
      created: schematicFixture({ usable: false, probed_at: '2026-08-29T10:00:00Z' }),
    })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'workers')
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    expect(await screen.findByText('Schematic created.')).toBeInTheDocument()
    expect(screen.getByText(/Not usable/)).toBeInTheDocument()
  })

  it('offers nothing rather than a stale catalog when the catalog cannot be fetched', async () => {
    stubFactory({
      fail: {
        path: '/api/v1/factory/extensions',
        status: 502,
        body: {
          type: problemType('upstream'),
          title: 'The Image Factory did not answer usably.',
          status: 502,
          code: 'upstream.factory-unavailable',
        },
      },
    })

    renderImages()

    expect(
      await screen.findByText(/extension catalog for v1\.13\.9 could not be fetched/),
    ).toBeInTheDocument()
    expect(screen.queryByRole('group', { name: 'System extensions' })).not.toBeInTheDocument()
  })
})

/**
 * The three usability states, one fixture each. They exist as three because
 * "the Factory refused" and "nobody asked" carry different repairs, and a
 * screen that showed two would send an operator to fix a schematic nothing has
 * found fault with.
 */
const USABLE = schematicFixture({
  id: 'a'.repeat(64),
  name: 'probed-good',
  usable: true,
  probed_at: '2026-08-29T10:00:00Z',
  probe_reason: '',
  extensions: ['siderolabs/intel-ucode'],
  arch: 'amd64',
})

const REFUSED = schematicFixture({
  id: 'b'.repeat(64),
  name: 'probed-bad',
  usable: false,
  probed_at: '2026-08-29T10:05:00Z',
  probe_reason: `${'b'.repeat(64)} at v1.13.9/amd64 answered HTTP 400`,
  // arm64, so the row assertions below cannot pass against a hardcoded amd64
  // or against a qualifier read from anything but this record.
  arch: 'arm64',
})

const UNPROBED = schematicFixture({
  id: 'c'.repeat(64),
  name: 'never-probed',
  usable: false,
  // The zero time. Not the same statement as "probed and refused".
  probed_at: '0001-01-01T00:00:00Z',
  probe_reason: '',
  // A record with no verdict still has an architecture it was asked about.
  arch: 'arm64',
})

/**
 * A record whose stored strings carry a right-to-left override.
 *
 * This case can no longer be created through the API: `name` and `cluster` go
 * through the same refusal predicate as `kernel_args` and `meta`,
 * so a POST carrying one is a 400. That is exactly why it needs a fixture. The
 * branch is unreachable from the form and therefore invisible to every other
 * test in this file, while the records it describes — anything stored before
 * that guard, anything an import writes — are still readable.
 *
 * U+202E is not a refused character on either side: the live differential
 * measured it round-tripping through the Factory unchanged, so holzkube-manager carries
 * it and has to render it safely rather than refuse it.
 */
const OVERRIDE_STORED = schematicFixture({
  id: 'd'.repeat(64),
  name: 'pwn\u202eRLO',
  usable: false,
  probed_at: '2026-08-29T10:05:00Z',
  probe_reason: 'the Factory said \u202edeifitnedinu\u202c at v1.13.9/amd64',
  arch: 'amd64',
})

/**
 * A record written before model.Schematic.Arch existed. Its architecture is
 * empty forever -- there is nothing on the record to recover it from -- and
 * those are precisely the records an earlier architecture leak produced.
 */
const PRE_ARCH = schematicFixture({
  id: 'd'.repeat(64),
  name: 'pre-arch',
  usable: true,
  probed_at: '2026-08-29T10:10:00Z',
  probe_reason: '',
  arch: '',
})

/**
 * A record that claims usability while carrying no probe timestamp.
 *
 * No request path produces one today -- the POST handler writes `usable` and
 * `probed_at` together -- which is exactly why the two of these are here. A
 * migration, an import or a hand-edited store file is not bound by what the
 * handler happens to do, and the badge is what an operator reads either way.
 *
 * Two fixtures rather than one parameterised fixture, because the two zero
 * forms arrive from different places: the empty string is what a hand-written
 * or partially-migrated JSON record carries, the `0001-01-01` timestamp is what
 * a decoded zero `time.Time` serialises to. `isProbed` accepts both, and a test
 * that covered one while claiming both is how it would quietly lose half its
 * job.
 */
const CLAIMED_UNPROBED_EMPTY = schematicFixture({
  id: 'e'.repeat(64),
  name: 'claims-no-timestamp',
  usable: true,
  probed_at: '',
  probe_reason: '',
  arch: 'arm64',
})

const CLAIMED_UNPROBED_ZERO_TIME = schematicFixture({
  id: 'f'.repeat(64),
  name: 'claims-zero-time',
  usable: true,
  probed_at: '0001-01-01T00:00:00Z',
  probe_reason: '',
  arch: 'amd64',
})

/** Opens the detail dialog for one saved schematic. */
async function openDetail(user: ReturnType<typeof userEvent.setup>, record: Schematic) {
  await user.click(await screen.findByRole('button', { name: `Schematic ${record.name}` }))
  return within(await screen.findByRole('dialog'))
}

describe('ImagesView — the saved schematics', () => {
  beforeEach(() => {
    vi.stubGlobal('scrollTo', vi.fn())
  })

  it('renders three distinguishable usability states and the reason for a refusal', async () => {
    stubFactory({ saved: [USABLE, REFUSED, UNPROBED, PRE_ARCH] })

    renderImages()

    const table = within(await screen.findByRole('table'))
    const good = within(table.getByRole('button', { name: 'Schematic probed-good' }))
    const bad = within(table.getByRole('button', { name: 'Schematic probed-bad' }))
    const unprobed = within(table.getByRole('button', { name: 'Schematic never-probed' }))
    const preArch = within(table.getByRole('button', { name: 'Schematic pre-arch' }))

    expect(good.getByText(/Usable — the build probe confirmed it/)).toBeInTheDocument()
    expect(bad.getByText(/Not usable — the Factory refused to build it/)).toBeInTheDocument()
    // The old copy asserted the probe "did not run". On the measured
    // common case it ran for a full thirty seconds and gave up, so the badge was
    // stating as fact something the record cannot support. The new wording
    // asserts neither, and the muted line below it states the disjunction.
    expect(unprobed.getByText(/Not verified — the build probe has no verdict/)).toBeInTheDocument()
    // The old copy asserted it as fact. The disjunction below still contains the
    // words "did not run", and must: it is one of the two possibilities. What
    // must be gone is the badge stating it as the answer.
    expect(unprobed.queryByText(/the build probe did not run/)).not.toBeInTheDocument()
    expect(unprobed.getByText(/either did not run or did not answer in time/)).toBeInTheDocument()
    expect(unprobed.getByText(/may still be buildable/)).toBeInTheDocument()

    // The verdict alone is not actionable; the reason is what makes it one.
    expect(bad.getByText(/answered HTTP 400/)).toBeInTheDocument()
    // And a schematic nobody probed is not accused of anything.
    expect(unprobed.queryByText(/answered HTTP/)).not.toBeInTheDocument()

    // Each row's verdict names the architecture it is about, read from
    // that row's own record. The three fixtures do not share an architecture, so
    // a qualifier taken from anywhere else fails here.
    expect(good.getByText('architecture: amd64')).toBeInTheDocument()
    expect(bad.getByText('architecture: arm64')).toBeInTheDocument()
    expect(unprobed.getByText('architecture: arm64')).toBeInTheDocument()

    // The regression guard for every record that exists today: written before
    // the field did, unqualified forever, and not dressed up with a guess.
    expect(preArch.getByText(/Usable — the build probe confirmed it/)).toBeInTheDocument()
    expect(preArch.queryByText(/^architecture:/)).not.toBeInTheDocument()
  })

  /**
   * The rendering contract for a stored bidi
   * control, applied and asserted rather than described.
   *
   * The claim is not that the cell looks tidy — a name that reverses its own
   * characters still reads oddly, and it should. The claim is containment: an
   * override inside a stored value reorders that value and nothing around it,
   * so the row cannot lie about which record it belongs to. `<bdi>` is
   * `unicode-bidi: isolate` by definition, which is why the assertion is on the
   * element and not on a class name.
   *
   * The probe reason and the detail heading are checked alongside the name
   * cell, because a contract applied to one of them is a contract nobody can
   * rely on for the others.
   */
  it('isolates every stored string a bidi override could otherwise reorder', async () => {
    stubFactory({ saved: [OVERRIDE_STORED] })
    const user = userEvent.setup()

    renderImages()

    const table = within(await screen.findByRole('table'))
    expect(table.getByText(OVERRIDE_STORED.name).tagName).toBe('BDI')
    expect(table.getByText(OVERRIDE_STORED.probe_reason).tagName).toBe('BDI')

    const detail = await openDetail(user, OVERRIDE_STORED)
    // The dialog heading and the canonical document are the two remaining
    // stored strings; the id is hex and the version is validated.
    expect(detail.getByRole('heading', { level: 2 }).textContent).toBe(OVERRIDE_STORED.name)
    const renderedNames = detail.getAllByText(OVERRIDE_STORED.name)
    expect(renderedNames.length).toBeGreaterThan(0)
    for (const element of renderedNames) {
      expect(element.tagName).toBe('BDI')
    }
    expect(detail.getByText(OVERRIDE_STORED.canonical.trim()).tagName).toBe('BDI')
  })

  it('names the architecture the new schematic was created at on the result panel', async () => {
    // The creation result is where an operator sees the verdict first, and it is
    // the one place the architecture was chosen rather than read back.
    stubFactory({ saved: [], created: schematicFixture({ name: 'fresh', arch: 'arm64' }) })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'fresh')
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    const panel = await screen.findByText('Schematic created.')
    const row = within(panel.parentElement as HTMLElement)
    expect(row.getByText(/Usable — the build probe confirmed it/)).toBeInTheDocument()
    expect(row.getByText('architecture: arm64')).toBeInTheDocument()
  })

  it('names the architecture the verdict is about, beside the verdict', async () => {
    // "Usable — the build probe confirmed it" is a claim
    // whose subject is missing until the record says which architecture was
    // probed. arm64 and not amd64 on purpose: the fixture default is amd64, so
    // an amd64 assertion would pass against a hardcoded qualifier.
    const arm = schematicFixture({ name: 'arm-workers', arch: 'arm64' })
    stubFactory({ saved: [arm] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, arm)

    expect(detail.getByText(/Usable — the build probe confirmed it/)).toBeInTheDocument()
    expect(detail.getByText('architecture: arm64')).toBeInTheDocument()
  })

  it('refuses a usable claim from a record with an empty probe timestamp', async () => {
    // The first zero form. `usable: true` with `probed_at: ''` is a record
    // asserting a confirmation nothing gave it, and the badge used to repeat the
    // assertion verbatim: `UsabilityVerdict` tested `usable` before it tested
    // whether the record held a verdict at all, so `isProbed` was never reached
    // on the one branch where an overclaim does damage -- it sends an operator
    // to install from an image no probe ever built.
    //
    // No state may make a stronger claim than the record supports.
    stubFactory({ saved: [CLAIMED_UNPROBED_EMPTY] })
    const user = userEvent.setup()

    renderImages()

    const table = within(await screen.findByRole('table'))
    const row = within(table.getByRole('button', { name: 'Schematic claims-no-timestamp' }))
    expect(row.getByText(/Not verified — the build probe has no verdict/)).toBeInTheDocument()
    expect(row.queryByText(/Usable — the build probe confirmed it/)).not.toBeInTheDocument()
    expect(row.getByText(/either did not run or did not answer in time/)).toBeInTheDocument()
    // The architecture qualifier is a property of the record, not of the
    // verdict, and reordering the verdict must not have taken it with it.
    expect(row.getByText('architecture: arm64')).toBeInTheDocument()

    // And the same record in the dialog: the badge is rendered in two places,
    // and a fix in one of them is not a fix.
    const detail = await openDetail(user, CLAIMED_UNPROBED_EMPTY)
    expect(detail.getByText(/Not verified — the build probe has no verdict/)).toBeInTheDocument()
    expect(detail.queryByText(/Usable — the build probe confirmed it/)).not.toBeInTheDocument()
    expect(detail.getByText('architecture: arm64')).toBeInTheDocument()
  })

  it('refuses a usable claim from a record carrying the zero timestamp', async () => {
    // The second zero form, and its own test rather than a parameter of
    // the one above. `0001-01-01T00:00:00Z` is a decoded zero `time.Time`; the
    // empty string is a hand-written or partially-migrated record. `isProbed`
    // answers for both, and only a case each keeps it answering for both.
    stubFactory({ saved: [CLAIMED_UNPROBED_ZERO_TIME] })
    const user = userEvent.setup()

    renderImages()

    const table = within(await screen.findByRole('table'))
    const row = within(table.getByRole('button', { name: 'Schematic claims-zero-time' }))
    expect(row.getByText(/Not verified — the build probe has no verdict/)).toBeInTheDocument()
    expect(row.queryByText(/Usable — the build probe confirmed it/)).not.toBeInTheDocument()
    expect(row.getByText('architecture: amd64')).toBeInTheDocument()

    const detail = await openDetail(user, CLAIMED_UNPROBED_ZERO_TIME)
    expect(detail.getByText(/Not verified — the build probe has no verdict/)).toBeInTheDocument()
    expect(detail.queryByText(/Usable — the build probe confirmed it/)).not.toBeInTheDocument()
    expect(detail.getByText('architecture: amd64')).toBeInTheDocument()
  })

  it("keeps the detail dialog's width class through the class merge", async () => {
    // Named for the merge rather than for the width because the
    // merge is what this can actually check. jsdom lays nothing out: it has no
    // viewport, applies no stylesheet and resolves no breakpoint, so a width
    // assertion here would be a sentence about a number nothing computed. What
    // *is* checkable is the defect itself, which was never a rendering
    // outcome -- `DialogContent` sets `sm:max-w-sm`, the caller set an
    // unprefixed `max-w-3xl`, tailwind-merge keys by variant as well as by
    // property, so both classes survived onto the element and the narrower one
    // won the cascade. The class attribute below is the exact artifact of that
    // merge, and it holds the wide rule at the same breakpoint as the default
    // and no longer holds the default.
    //
    // The pixel half of this claim is images.browser.test.tsx's: its first
    // assertion is that this dialog measures wider than the old
    // 384px at a wide viewport. Neither test is sufficient alone -- this one
    // says the right classes reach the element, that one says the browser then
    // does something with them.
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    await openDetail(user, USABLE)

    const dialog = await screen.findByRole('dialog')
    const classes = (dialog.getAttribute('class') ?? '').split(/\s+/)

    expect(classes).toContain('sm:max-w-3xl')
    expect(classes).not.toContain('sm:max-w-sm')
    // The unprefixed form is the trap, not a second acceptable answer: it would
    // reintroduce the same silent loss and would also clobber the base
    // small-screen rule asserted below.
    expect(classes).not.toContain('max-w-3xl')
    // Below the breakpoint the component's own rule is still the one that
    // applies; widening the dialog must not have taken the narrow-viewport
    // margin with it.
    expect(classes).toContain('max-w-[calc(100%-2rem)]')
  })

  it('leaves a record written before the architecture existed unqualified', async () => {
    // Every schematic stored before model.Schematic.Arch existed decodes with an
    // empty architecture -- and those are precisely the records an earlier
    // architecture leak produced. Dressing one up with a qualifier nobody
    // measured would be the same lie in a new place, so the badge stays
    // unqualified.
    const old = schematicFixture({ name: 'pre-arch', arch: '' })
    stubFactory({ saved: [old] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, old)

    expect(detail.getByText(/Usable — the build probe confirmed it/)).toBeInTheDocument()
    expect(detail.queryByText(/^architecture:/)).not.toBeInTheDocument()
  })

  it("warns about a stored record on the server's terms rather than the form's", async () => {
    // The server warns on presence -- len(ExtraKernelArgs) > 0 and
    // len(Meta) > 0 -- while this panel used to warn only on a non-blank entry.
    // The two agree only for records this form created, because submit drops
    // blank rows before sending; a record written through the API keeps them,
    // and the detail panel then showed nothing for a schematic the server's own
    // Warnings() warns about. The same schematic warning on the create panel
    // and not when it is reopened is worse than either alone -- it teaches the
    // operator that the panel cannot be trusted.
    const authoredElsewhere = schematicFixture({
      name: 'api-authored',
      kernel_args: [''],
      meta: [{ key: 10, value: '' }],
    })
    stubFactory({ saved: [authoredElsewhere] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, authoredElsewhere)

    const warning = await detail.findByRole('alert', { name: 'Schematic warnings' })
    expect(warning).toHaveTextContent('schematic.installer-ignores-kernel-args')
    expect(warning).toHaveTextContent('schematic.installer-ignores-meta')
  })

  it('shows the schematic id in full — it is what a machine config refers to', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    // Scoped to the Schematic ID heading's own paragraph rather than the whole
    // dialog. Since ReferenceValue wraps each path segment in its own element,
    // the asset references below also contain an element whose entire text is
    // the id -- `/image/<id>/<version>/...` has the id as one segment -- so an
    // unscoped exact-text query now matches three elements. All three are the id
    // shown in full; this test is about the one under the heading.
    const idHeading = detail.getByRole('heading', { name: 'Schematic ID' })
    const idPanel = idHeading.parentElement
    expect(idPanel).not.toBeNull()
    expect(within(idPanel as HTMLElement).getByText(USABLE.id)).toBeInTheDocument()
    expect(detail.getByText(USABLE.canonical.trim())).toBeInTheDocument()
  })

  it('renders the installer reference on the same panel as the ISO URL', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    const iso = await detail.findByLabelText('ISO reference')
    const installer = detail.getByLabelText('Installer reference')

    expect(iso).toHaveTextContent(`/image/${USABLE.id}/v1.13.9/metal-amd64.iso`)
    expect(installer).toHaveTextContent(`metal-installer/${USABLE.id}:v1.13.9`)
    // An ISO from one schematic and an installer from another is a known
    // drift, so the sentence saying so is part of the panel.
    expect(detail.getByText(/must share this schematic/)).toBeInTheDocument()
  })

  it('shows the operator what was not proven about the installer reference', async () => {
    // The reference is usable, so it is still rendered; what was missing
    // was any statement that the preferred repository name had never actually
    // been ruled out. A warning that only reaches a log is not a warning to the
    // person reading the reference.
    const detailText =
      'This installer reference names the repository "installer", which answered for v1.13.9. ' +
      'The preferred repository metal-installer did not answer at all, so it was never ruled out.'
    stubFactory({
      saved: [USABLE],
      assetWarnings: [{ code: WARNING_INSTALLER_REPO_FALLBACK_UNVERIFIED, detail: detailText }],
    })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    await detail.findByLabelText('Installer reference')

    const box = await detail.findByRole('alert', { name: 'Installer reference warnings' })
    expect(within(box).getByText(WARNING_INSTALLER_REPO_FALLBACK_UNVERIFIED)).toBeInTheDocument()
    expect(within(box).getByText(detailText)).toBeInTheDocument()

    // The heading must describe the reference, not the schematic: this warning
    // says nothing about an ISO diverging from an installed system.
    expect(within(box).queryByText(/produce an ISO and an installed system that differ/)).toBeNull()
  })

  it('renders no warning box when the installer repository name was proven', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    await detail.findByLabelText('Installer reference')
    expect(detail.queryByRole('alert', { name: 'Installer reference warnings' })).toBeNull()
  })

  /*
   * The client half of the unresolved installer. The server used to answer `502` with nothing at all
   * when the installer could not be resolved, and this panel rendered one
   * hardcoded sentence for it — a sentence that never read `assets.error`, never
   * named SecureBoot, and never said which of the two opposite remedies applied.
   * No test covered that branch at all, which is how it stayed that way.
   */

  const UNAVAILABLE_DETAIL =
    'The Image Factory did not answer usably: resolving the installer image reference for v1.13.9.'
  const REJECTED_DETAIL =
    'The Image Factory refused: resolving the installer image reference for v1.13.9.'

  it('renders the four references it did receive when the installer could not be resolved', async () => {
    stubFactory({
      saved: [USABLE],
      installerError: { code: CODE_UPSTREAM_FACTORY_UNAVAILABLE, detail: UNAVAILABLE_DETAIL },
    })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    // All four, with their exact values. They never touched the registry, so a
    // registry that would not answer cannot have made any of them wrong.
    expect(await detail.findByLabelText('ISO reference')).toHaveTextContent(
      `https://factory.talos.dev/image/${USABLE.id}/v1.13.9/metal-amd64.iso`,
    )
    expect(detail.getByLabelText('PXE reference')).toHaveTextContent(
      `https://factory.talos.dev/pxe/${USABLE.id}/v1.13.9/metal-amd64`,
    )
    expect(detail.getByLabelText('Disk image reference')).toHaveTextContent(
      `https://factory.talos.dev/image/${USABLE.id}/v1.13.9/metal-amd64.raw.zst`,
    )
    expect(detail.getByLabelText('Kernel cmdline reference')).toHaveTextContent(
      `https://factory.talos.dev/image/${USABLE.id}/v1.13.9/cmdline-metal-amd64`,
    )

    // The installer row is present and says why it is empty. Omitting it would
    // leave a grid of four rows that reads as complete.
    const installer = detail.getByLabelText('Installer reference')
    const reason = within(installer).getByRole('alert')

    // The sentence is the server's, not a third one written here.
    expect(reason).toHaveTextContent(UNAVAILABLE_DETAIL)
    // ... and the remedy is the retryable one.
    expect(reason).toMatchTextContent(/again/i)
    expect(reason).not.toMatchTextContent(/no installer/i)
  })

  it('separates a refused installer from a registry that did not answer', async () => {
    stubFactory({
      saved: [USABLE],
      installerError: { code: CODE_UPSTREAM_FACTORY_REJECTED, detail: REJECTED_DETAIL },
    })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    await detail.findByLabelText('ISO reference')
    const reason = within(detail.getByLabelText('Installer reference')).getByRole('alert')

    expect(reason).toHaveTextContent(REJECTED_DETAIL)
    // The two remedies are opposite, so the two sentences must be too. A refusal
    // is a verdict about this version: asking again reproduces it exactly.
    expect(reason).toMatchTextContent(/no installer/i)
    expect(reason).not.toMatchTextContent(/asking again may/i)
  })

  it('names SecureBoot, and what unticking it would ask instead, only when it was ticked', async () => {
    stubFactory({
      saved: [USABLE],
      installerError: { code: CODE_UPSTREAM_FACTORY_REJECTED, detail: REJECTED_DETAIL },
    })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    // The flag is a query parameter and never reaches the stored record, so the
    // client is the only place that knows this request asked for it. Before the
    // box is ticked, nothing may claim it did.
    const before = within(detail.getByLabelText('Installer reference'))
    expect(before.queryByText(/SecureBoot/)).toBeNull()

    await user.click(detail.getByRole('checkbox', { name: 'SecureBoot' }))

    await waitFor(() => {
      const row = within(detail.getByLabelText('Installer reference'))
      expect(row.getByText(/SecureBoot/)).toBeInTheDocument()
      // It must say what unticking asks — a different image — and must not read
      // as an offer to use the ordinary installer for a SecureBoot ISO, which is
      // the drift the whole resolution exists to prevent.
      // Only up to 1.13 is that a different image; from 1.14 it is the same one
      // on the public Factory.
      expect(
        row.getByText(/Up to Talos 1\.13 .*does not produce a SecureBoot node/),
      ).toBeInTheDocument()
      expect(
        row.getByText(/From 1\.14 the public Image Factory serves one signed installer/),
      ).toBeInTheDocument()
    })
  })

  it('shows one error and no reference grid when the assets request itself fails', async () => {
    stubFactory({
      saved: [USABLE],
      fail: {
        path: `/api/v1/schematics/${USABLE.id}/assets`,
        status: 400,
        body: {
          type: problemType('validation'),
          title: 'Request is not valid',
          status: 400,
          detail: '"riscv64" is not an architecture the Factory builds for.',
          code: 'validation.failed',
        },
      },
    })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    // The server's own sentence, rather than the sentence this panel used to
    // hardcode for every failure it could have.
    expect(await detail.findByRole('alert', { name: 'Asset references failed' })).toHaveTextContent(
      '"riscv64" is not an architecture the Factory builds for.',
    )
    // Nothing was computed, so nothing is shown. A request that fails before the
    // URL builders is not a partial answer.
    expect(detail.queryByLabelText('ISO reference')).toBeNull()
    expect(detail.queryByLabelText('Installer reference')).toBeNull()
  })

  it('renders each path segment as its own element and the reference as one string', async () => {
    // This replaces a test named `cannot split a repository name across a line
    // break`, which asserted that the class string lacked two utilities and that
    // the text content was intact. Both stayed true while the name split, so it
    // passed throughout: UAX #14 offers a break after U+002D HYPHEN-MINUS
    // regardless of `overflow-wrap` and `word-break`, and every installer name is
    // hyphenated. It was then cited as evidence that the gap was refuted, which
    // is what a test named for a property it cannot check is for.
    //
    // THE LINE-BREAK PROPERTY IS NOT ASSERTED HERE AND CANNOT BE. jsdom performs
    // no layout, so nothing in this file can tell a name that splits from one
    // that does not. It is measured in `images.browser.test.tsx`, which counts
    // line boxes for all four installer repository names at every width in a
    // swept range, in an engine that lays out.
    //
    // What this checks is the structure that fix is made of, which jsdom can see
    // honestly: the segments are separate elements each carrying the rule that
    // suppresses soft wrapping inside it, `<wbr />` sits between them as the only
    // offered break point, and the text content is still exactly the reference.
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    const installer = await detail.findByLabelText('Installer reference')
    const reference = `factory.talos.dev/metal-installer/${USABLE.id}:v1.13.9`

    // The whole reference is still one string: the Copy control writes this
    // value and a mouse selection yields the rendered text. A mitigation that
    // swapped the hyphen for U+2011 would satisfy a line-box measurement and
    // hand out something that is not a valid OCI reference, so this assertion is
    // what forbids that class of fix.
    expect(installer).toHaveTextContent(reference)

    const value = installer.querySelector('[data-reference]')
    expect(value).not.toBeNull()
    expect(value?.textContent).toBe(reference)

    const segments = Array.from(value?.querySelectorAll('span') ?? [])
    expect(segments.map((each) => each.textContent)).toEqual([
      'factory.talos.dev',
      'metal-installer',
      `${USABLE.id}:v1.13.9`,
    ])
    for (const segment of segments) {
      expect(segment.className).toContain('whitespace-nowrap')
    }

    // The `<wbr />` elements are OUTSIDE the segment elements. Inside one they
    // would be suppressed along with every other break opportunity there, and
    // the reference could then not wrap anywhere at all.
    const breaks = Array.from(value?.querySelectorAll('wbr') ?? [])
    expect(breaks).toHaveLength(segments.length - 1)
    for (const each of breaks) {
      expect(each.closest('span[class*="whitespace-nowrap"]')).toBeNull()
    }
  })

  it('changes every asset URL when the architecture control changes', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    const labels = ['ISO', 'PXE', 'Disk image', 'Kernel cmdline']
    for (const label of labels) {
      expect(await detail.findByLabelText(`${label} reference`)).toHaveTextContent('metal-amd64')
    }

    await user.click(detail.getByRole('combobox', { name: 'Architecture' }))
    await user.click(await screen.findByRole('option', { name: 'arm64' }))

    for (const label of labels) {
      await waitFor(() =>
        expect(detail.getByLabelText(`${label} reference`)).toHaveTextContent('metal-arm64'),
      )
      expect(detail.getByLabelText(`${label} reference`)).not.toHaveTextContent('metal-amd64')
    }
  })

  it('remembers the architecture rather than defaulting to the developer machine', async () => {
    localStorage.setItem(ARCH_STORAGE_KEY, 'arm64')
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    expect(await detail.findByLabelText('ISO reference')).toHaveTextContent('metal-arm64')
  })

  /**
   * The architecture regression, and the reason the two architectures were split.
   *
   * Reading somebody else's saved schematic at another architecture is a
   * question. What the operator builds is a preference. This asserts that the
   * answer to the question never rewrites the preference -- neither the
   * control the next schematic is created from, nor the value that outlives
   * the session.
   */
  it('does not let the asset panel rewrite the remembered architecture', async () => {
    localStorage.setItem(ARCH_STORAGE_KEY, 'amd64')
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)
    expect(await detail.findByLabelText('ISO reference')).toHaveTextContent('metal-amd64')

    await user.click(detail.getByRole('combobox', { name: 'Architecture' }))
    await user.click(await screen.findByRole('option', { name: 'arm64' }))
    await waitFor(() =>
      expect(detail.getByLabelText('ISO reference')).toHaveTextContent('metal-arm64'),
    )

    // Close first. While the modal is open Radix marks the rest of the app
    // aria-hidden, so a role query for the form's control finds nothing and
    // the assertion below would pass for the wrong reason.
    await user.click(detail.getByRole('button', { name: 'Close' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())

    expect(screen.getByRole('combobox', { name: 'Architecture' })).toHaveTextContent('amd64')
    expect(localStorage.getItem(ARCH_STORAGE_KEY)).toBe('amd64')

    // And reopening starts the panel from the remembered value again rather
    // than from the last thing the panel happened to be asked.
    const reopened = await openDetail(user, USABLE)
    expect(await reopened.findByLabelText('ISO reference')).toHaveTextContent('metal-amd64')
  })

  it('creates the next schematic for the architecture the form shows, not the one just inspected', async () => {
    localStorage.setItem(ARCH_STORAGE_KEY, 'amd64')
    const fetchMock = stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)
    await detail.findByLabelText('ISO reference')

    await user.click(detail.getByRole('combobox', { name: 'Architecture' }))
    await user.click(await screen.findByRole('option', { name: 'arm64' }))
    await waitFor(() =>
      expect(detail.getByLabelText('ISO reference')).toHaveTextContent('metal-arm64'),
    )

    await user.click(detail.getByRole('button', { name: 'Close' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())

    await user.type(screen.getByLabelText('Name'), 'workers')
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    await waitFor(() => expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(1))
    const posted = bodiesPostedTo(fetchMock, '/api/v1/schematics')[0] as { arch: string }
    expect(posted.arch).toBe('amd64')
  })

  it('adds the secure-boot suffix to the rendered ISO URL when the toggle is on', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    expect(await detail.findByLabelText('ISO reference')).toHaveTextContent('metal-amd64.iso')

    await user.click(detail.getByRole('checkbox', { name: 'SecureBoot' }))

    await waitFor(() =>
      expect(detail.getByLabelText('ISO reference')).toHaveTextContent(
        'metal-amd64-secureboot.iso',
      ),
    )
  })

  it('copies a reference to the clipboard', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    await detail.findByLabelText('ISO reference')
    await user.click(detail.getByRole('button', { name: 'Copy ISO' }))

    await waitFor(async () =>
      expect(await navigator.clipboard.readText()).toBe(
        `https://factory.talos.dev/image/${USABLE.id}/v1.13.9/metal-amd64.iso`,
      ),
    )

    await user.click(detail.getByRole('button', { name: 'Copy Schematic ID' }))
    await waitFor(async () => expect(await navigator.clipboard.readText()).toBe(USABLE.id))
  })

  /**
   * The button had one boolean for three situations. Once it read "Copied" it
   * read "Copied" for the life of the panel, so a second copy -- of a different
   * reference, from a different row -- changed nothing on screen and an
   * operator had no way to tell the click had registered.
   */
  it('returns the copy button to its resting label so a second copy is visible', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    await detail.findByLabelText('ISO reference')
    const button = detail.getByRole('button', { name: 'Copy ISO' })
    expect(button).toHaveTextContent('Copy')

    await user.click(button)
    await waitFor(() => expect(button).toHaveTextContent('Copied'))

    // Real time rather than fake: this component is inside a react-query tree
    // and swapping the clock out from under it makes every later case in this
    // file wait on a timer that no longer advances.
    await waitFor(() => expect(button).not.toHaveTextContent('Copied'), {
      timeout: COPY_FEEDBACK_MS * 3,
    })
    expect(button).toHaveTextContent('Copy')
  })

  /**
   * The button carries an aria-label, which replaces everything inside it for a
   * screen reader, so a live region inside it was never read. The outcome is
   * announced by a status region next to the button instead.
   */
  it('announces the copy outcome from a live region outside the button', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)
    await detail.findByLabelText('ISO reference')
    const button = detail.getByRole('button', { name: 'Copy ISO' })

    await user.click(button)

    const status = await detail.findByText('ISO copied to the clipboard')
    expect(status).toHaveAttribute('aria-live', 'polite')
    expect(button).not.toContainElement(status)
  })

  /**
   * A clipboard the browser refuses is the ordinary case outside a secure
   * origin, which is where this product lives whenever it is reached by IP
   * address. Rendering that as the resting label told the operator nothing had
   * been asked for.
   */
  it('says so when the browser has no clipboard at all', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    const original = navigator.clipboard
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true })

    try {
      renderImages()
      const detail = await openDetail(user, USABLE)

      await detail.findByLabelText('ISO reference')
      const button = detail.getByRole('button', { name: 'Copy ISO' })
      await user.click(button)

      await waitFor(() => expect(button).toHaveTextContent('Copy failed'))
    } finally {
      Object.defineProperty(navigator, 'clipboard', { value: original, configurable: true })
    }
  })

  it('says so when the browser refuses the clipboard', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    const refusing = {
      writeText: () => Promise.reject(new Error('not allowed')),
      readText: () => Promise.resolve(''),
    }
    const original = navigator.clipboard
    Object.defineProperty(navigator, 'clipboard', { value: refusing, configurable: true })

    try {
      renderImages()
      const detail = await openDetail(user, USABLE)

      await detail.findByLabelText('ISO reference')
      const button = detail.getByRole('button', { name: 'Copy ISO' })
      await user.click(button)

      await waitFor(() => expect(button).toHaveTextContent('Copy failed'))
    } finally {
      Object.defineProperty(navigator, 'clipboard', { value: original, configurable: true })
    }
  })

  /**
   * The warning box says "asking again may produce a different reference", and
   * it says it three lines above a URL the operator has already copied. The
   * mark sits on the value it is about.
   */
  it('marks a provisional installer reference on the row itself', async () => {
    stubFactory({
      saved: [USABLE],
      assetWarnings: [
        {
          code: WARNING_INSTALLER_REPO_FALLBACK_UNVERIFIED,
          detail: 'The preferred repository did not answer at all.',
        },
      ],
    })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    const row = await detail.findByLabelText('Installer reference')
    expect(within(row).getByText(/provisional/i)).toBeInTheDocument()

    // And not on a reference nobody said anything provisional about.
    const iso = detail.getByLabelText('ISO reference')
    expect(within(iso).queryByText(/provisional/i)).toBeNull()
  })

  it('does not mark the installer reference when nothing is provisional', async () => {
    stubFactory({ saved: [USABLE] })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    const row = await detail.findByLabelText('Installer reference')
    expect(within(row).queryByText(/provisional/i)).toBeNull()
  })

  it('deletes through the existing sudo dialog and adds no confirmation of its own', async () => {
    const fetchMock = stubFactory({ saved: [USABLE], sudoRequired: true })
    const challenges: SudoChallenge[] = []
    onSudoRequired((challenge) => {
      challenges.push(challenge)
      // Declined, so the request is not replayed. What is under test is that
      // the ask reached the existing dialog at all.
      challenge.settle(false)
    })

    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    await user.click(detail.getByRole('button', { name: 'Delete schematic' }))

    await waitFor(() => expect(challenges).toHaveLength(1))
    // Named, so the prompt says what it is asking about.
    expect(challenges[0]?.action).toBe('Delete this schematic (probed-good)')

    // Exactly one DELETE was attempted, and no second confirmation of this
    // screen's own stood in front of it -- a second "are you sure?" trains the
    // operator to click past the first.
    const deletes = fetchMock.mock.calls.filter(
      (call) => (call[1] as RequestInit | undefined)?.method === 'DELETE',
    )
    expect(deletes).toHaveLength(1)
    expect(String(deletes[0]?.[0])).toBe(`/api/v1/schematics/${USABLE.id}`)

    onSudoRequired(null)
  })

  /**
   * The measured failure was once a modal whose entire text content was the
   * word "Close" -- visibleTextLength: 5. These two assert the sentence rather
   * than a length, and assert that the two reasons are told apart: a record
   * that is gone and a fetch that failed carry different repairs.
   *
   * `fail` matches on a path prefix, so scoping it to `/api/v1/schematics/`
   * also catches the assets request for the same id. That is deliberate and
   * not a leak in the fixture: the error branch renders no asset panel, so
   * nothing asks for them.
   */
  const NOT_FOUND_PROBLEM = {
    type: problemType('not-found'),
    title: 'Not found',
    status: 404,
    detail: 'No such schematic.',
    code: 'notfound.schematic',
  }

  const STORE_FAILURE_PROBLEM = {
    type: problemType('internal'),
    title: 'Internal error',
    status: 500,
    code: 'internal.unexpected',
  }

  it('says a schematic is no longer stored instead of opening an empty dialog', async () => {
    const fetchMock = stubFactory({
      saved: [USABLE],
      fail: { path: '/api/v1/schematics/', status: 404, body: NOT_FOUND_PROBLEM },
    })
    const user = userEvent.setup()

    renderImages()
    await screen.findByRole('button', { name: `Schematic ${USABLE.name}` })
    const before = listFetchCount(fetchMock)

    const detail = await openDetail(user, USABLE)

    expect(await detail.findByRole('alert')).toMatchTextContent(/no longer stored/i)
    // The id is only recoverable from a stored record; the Factory will not
    // enumerate schematics. The dialog has to say so.
    expect(detail.getByText(/will not list schematics back/i)).toBeInTheDocument()
    expect(detail.getByRole('button', { name: 'Close' })).toBeInTheDocument()

    // Nothing that acts on a record that is not there.
    expect(detail.queryByRole('button', { name: 'Delete schematic' })).not.toBeInTheDocument()
    expect(detail.queryByText(/Factory-canonical document/)).not.toBeInTheDocument()
    expect(detail.queryByText('Assets')).not.toBeInTheDocument()

    // And the stale row is asked about again, so it leaves the list.
    await waitFor(() => expect(listFetchCount(fetchMock)).toBeGreaterThan(before))
  })

  it('distinguishes a failed fetch from a deleted schematic and keeps the row', async () => {
    const fetchMock = stubFactory({
      saved: [USABLE],
      fail: { path: '/api/v1/schematics/', status: 500, body: STORE_FAILURE_PROBLEM },
    })
    const user = userEvent.setup()

    renderImages()
    await screen.findByRole('button', { name: `Schematic ${USABLE.name}` })
    const before = listFetchCount(fetchMock)

    const detail = await openDetail(user, USABLE)

    expect(await detail.findByRole('alert')).toMatchTextContent(/could not be loaded/i)
    // Explicitly not the deletion sentence: a transport or store failure says
    // nothing about whether the record still exists.
    expect(detail.queryByText(/no longer stored/i)).not.toBeInTheDocument()
    expect(detail.queryByText(/deleted/i)).not.toBeInTheDocument()
    expect(detail.queryByRole('button', { name: 'Delete schematic' })).not.toBeInTheDocument()

    // Dropping the row on a 500 would remove the operator's only
    // recoverable reference to the id at the moment the server is unwell.
    //
    // Closed first, for the same reason as the architecture regression above:
    // an open modal marks the rest of the app aria-hidden, so a role query for
    // the table row finds nothing while it is up.
    await user.click(detail.getByRole('button', { name: 'Close' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())

    expect(listFetchCount(fetchMock)).toBe(before)
    expect(screen.getByRole('button', { name: `Schematic ${USABLE.name}` })).toBeInTheDocument()
  })
})

/**
 * The two places an operator waits on an upstream, and the ceiling each of them
 * states.
 *
 * The number in each sentence is the route budget the server actually enforces,
 * and internal/httpapi/handlers/budget_drift_test.go is what holds the two
 * equal. These tests assert the other half: that the sentence is rendered while
 * the request is in flight and is gone when it is not. A number that is correct
 * and never shown is not a ceiling anybody has been told about.
 *
 * The ceiling is not progress. What the screen shows beside it -- the named
 * state and a measured usual time -- is asserted below; see the comments
 * beside the two constants and the wait component in images.tsx.
 */
describe('ImagesView — the two waits state their ceiling', () => {
  beforeEach(() => {
    vi.stubGlobal('scrollTo', vi.fn())
  })

  it('states the create ceiling while the create is in flight and not before', async () => {
    let release = (): void => undefined
    const held = new Promise<void>((resolve) => {
      release = resolve
    })
    stubFactory({ hold: { path: '/api/v1/schematics', method: 'POST', release: held } })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()
    await user.type(screen.getByLabelText('Name'), 'workers')

    // Nothing is claimed before there is anything to wait for.
    expect(screen.queryByText(/gives up after/i)).not.toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    const stated = await screen.findByText(/gives up after/i)
    expect(stated).toHaveTextContent(`${CREATE_WAIT_SECONDS} seconds`)

    // The ceiling is still a ceiling. An expected duration belongs BESIDE
    // it, not instead of it, and the two must not be confused:
    // this sentence says what the server will spend before giving up, and it
    // must never read as what the wait is expected to take.
    expect(stated.textContent ?? '').not.toMatch(/takes about|estimated|roughly|usually/i)

    // And with nothing measured yet, no number is invented. This is the half
    // that makes "measured, never estimated" checkable rather than a promise:
    // localStorage is empty in this test, so the screen has to say so.
    const named = await screen.findByText(/Building the image/i)
    expect(named).toBeInTheDocument()
    expect(screen.getByText(/no usual time to compare against/i)).toBeInTheDocument()

    release()
    await waitFor(() => expect(screen.queryByText(/gives up after/i)).not.toBeInTheDocument())
  })

  it('names a measured usual time once one has been measured, and never before', async () => {
    // The other half, and the one that decides whether
    // "expected duration" is a prediction or an invention. The operator's
    // decision of 2026-09-17 was that this number comes from what actually
    // happened; this seeds the record of three earlier waits and asserts the
    // screen reports their middle rather than a constant.
    recordDuration('factory.create', 20)
    recordDuration('factory.create', 18)
    recordDuration('factory.create', 22)

    let release = (): void => undefined
    const held = new Promise<void>((resolve) => {
      release = resolve
    })
    stubFactory({ hold: { path: '/api/v1/schematics', method: 'POST', release: held } })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()
    await user.type(screen.getByLabelText('Name'), 'workers')
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    const usual = await screen.findByText(/Usually about/i)
    // The median of 18, 20 and 22, phrased as a duration. Not the ceiling,
    // which is 120 and appears in the same block as a different sentence.
    expect(usual).toHaveTextContent('20s')
    expect(screen.queryByText(/no usual time to compare against/i)).not.toBeInTheDocument()

    release()
  })

  it('states the assets ceiling while the resolution is in flight and not after', async () => {
    let release = (): void => undefined
    const held = new Promise<void>((resolve) => {
      release = resolve
    })
    stubFactory({
      saved: [USABLE],
      hold: { path: `/api/v1/schematics/${USABLE.id}/assets`, release: held },
    })
    const user = userEvent.setup()

    renderImages()
    const detail = await openDetail(user, USABLE)

    const stated = await detail.findByText(/gives up after/i)
    expect(stated).toHaveTextContent(`${ASSETS_WAIT_SECONDS} seconds`)
    expect(stated.textContent ?? '').not.toMatch(/takes about|estimated|roughly|usually/i)
    expect(await detail.findByText(/Resolving the installer reference/i)).toBeInTheDocument()

    release()
    // The references arrive and the sentence goes with them: a ceiling that
    // outlives the wait it bounds is a ceiling that means nothing.
    expect(await detail.findByLabelText('Installer reference')).toBeInTheDocument()
    await waitFor(() => expect(detail.queryByText(/gives up after/i)).not.toBeInTheDocument())
  })
})

/**
 * The recovery the no-verdict badge now names, and the refetch that keeps the
 * saved list honest about it.
 *
 * A `409` on the create route now refreshes the probe fields of the record it
 * refuses, so "the create failed" no longer implies "nothing changed". Two
 * things follow: the badge can name a recovery it could not name while the
 * probe-budget question was open, and a failed create has to refetch the
 * list it may just have changed.
 *
 * The recovery is a re-submission answered as an error. It is not a re-probe
 * route, it is not discoverable from the list, and the probe it runs can time
 * out exactly as the first one did -- which is why the copy asserted below
 * offers a retry and never a verdict.
 */
const RECOVERY_COPY =
  'The probe either did not run or did not answer in time. The schematic may still be ' +
  'buildable. Submitting the identical customisation again runs the probe again and updates ' +
  'this verdict in place; that submission is still answered as a conflict, because the ' +
  'schematic already exists.'

/** The rendered text with its JSX whitespace collapsed. */
function collapsed(element: HTMLElement): string {
  return (element.textContent ?? '').replace(/\s+/g, ' ').trim()
}

describe('ImagesView — the recovery a missing verdict has', () => {
  beforeEach(() => {
    vi.stubGlobal('scrollTo', vi.fn())
  })

  it('names the recovery on the no-verdict badge, and what it will look like', async () => {
    stubFactory({ saved: [UNPROBED] })

    renderImages()

    const table = within(await screen.findByRole('table'))
    const unprobed = within(table.getByRole('button', { name: 'Schematic never-probed' }))

    // The badge itself is unchanged: it still asserts only that there is no
    // verdict, which is the one thing true in both of the record's cases.
    expect(unprobed.getByText(/Not verified — the build probe has no verdict/)).toBeInTheDocument()

    // The muted line is asserted whole rather than by fragments. An added
    // promise -- "and it will then be verified" -- is a change to this string
    // and fails here, which a set of `toContain` checks would not catch.
    const muted = unprobed.getByText(/either did not run or did not answer in time/)
    expect(collapsed(muted)).toBe(RECOVERY_COPY)
  })

  it('leaves the usable and refused branches exactly as they were', async () => {
    stubFactory({ saved: [USABLE, REFUSED] })

    renderImages()

    const table = within(await screen.findByRole('table'))
    const good = within(table.getByRole('button', { name: 'Schematic probed-good' }))
    const bad = within(table.getByRole('button', { name: 'Schematic probed-bad' }))

    expect(good.getByText(/Usable — the build probe confirmed it/)).toBeInTheDocument()
    expect(bad.getByText(/Not usable — the Factory refused to build it/)).toBeInTheDocument()
    // Neither branch acquired the recovery sentence: a record that has a
    // verdict has nothing to recover.
    expect(good.queryByText(/Submitting the identical customisation again/)).not.toBeInTheDocument()
    expect(bad.queryByText(/Submitting the identical customisation again/)).not.toBeInTheDocument()
  })

  it('refetches the saved list after a create that failed', async () => {
    const fetchMock = stubFactory({
      saved: [UNPROBED],
      fail: {
        path: '/api/v1/schematics',
        method: 'POST',
        status: 409,
        body: {
          type: problemType('conflict'),
          title: 'Request conflicts with the current state',
          status: 409,
          detail:
            'This schematic already exists. The build probe ran again as part of this ' +
            'submission and this schematic builds, so the stored verdict was refreshed.',
          code: 'store.conflict',
        },
      },
    })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()
    await waitFor(() => expect(listFetchCount(fetchMock)).toBe(1))

    await user.type(screen.getByLabelText('Name'), 'already-there')
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    expect(await screen.findByRole('alert', { name: 'Create failed' })).toBeInTheDocument()
    // A 409 can now write the probe fields of an existing record, so a list left
    // un-refetched shows the stale badge for the record this submission just
    // refreshed.
    await waitFor(() => expect(listFetchCount(fetchMock)).toBe(2))
  })

  it('keeps the failed create sentence through the refetch and drops it on an edit', async () => {
    const detail =
      'This schematic already exists. The stored verdict was not refreshed, because the build ' +
      'probe did not answer this time either.'
    const fetchMock = stubFactory({
      saved: [UNPROBED],
      fail: {
        path: '/api/v1/schematics',
        method: 'POST',
        status: 409,
        body: {
          type: problemType('conflict'),
          title: 'Request conflicts with the current state',
          status: 409,
          detail,
          code: 'store.conflict',
        },
      },
    })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'already-there')
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    // The operator reads the server's own sentence, the way the assets panel
    // reads the installer error's, rather than one invented in the browser.
    const alert = await screen.findByRole('alert', { name: 'Create failed' })
    expect(collapsed(alert)).toBe(detail)

    // The refetch the previous case asserts must not take the sentence with it.
    // The fingerprint effect depends on the form fields and deliberately not on
    // the mutation's state; an onSettled that made it fire would clear an error
    // the operator has not yet read.
    await waitFor(() => expect(listFetchCount(fetchMock)).toBe(2))
    expect(screen.getByRole('alert', { name: 'Create failed' })).toBeInTheDocument()

    // And it is still cleared by the thing that should clear it: a form edit,
    // which makes the sentence about a submission that has been replaced.
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'something-else' } })
    await waitFor(() =>
      expect(screen.queryByRole('alert', { name: 'Create failed' })).not.toBeInTheDocument(),
    )
  })
})

/**
 * Filing a schematic under a cluster.
 *
 * The field existed on the record from the start and was read by nothing --
 * stored, validated, and then dropped. The provisioning plan reads it now and
 * warns when a machine joining one cluster boots a schematic filed under
 * another, which is what made an input for it worth having: until the server
 * read the value, offering the operator a control to set it would have been a
 * control that does nothing.
 *
 * It is filing and not a constraint. The image is identical whichever cluster
 * it is installed into.
 */
describe('the schematic form files a schematic under a cluster', () => {
  const HOMELAB = 'c'.repeat(26)
  const LAB2 = 'd'.repeat(26)

  it('sends the id of the cluster that was chosen', async () => {
    const fetchMock = stubFactory({
      clusters: [clusterFixture(HOMELAB, 'homelab'), clusterFixture(LAB2, 'lab2')],
    })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'workers')
    await user.click(screen.getByRole('combobox', { name: 'Cluster' }))
    await user.click(await screen.findByRole('option', { name: 'lab2' }))
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    await waitFor(() => expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(1))
    const [body] = bodiesPostedTo(fetchMock, '/api/v1/schematics') as [{ cluster: string }]
    expect(body.cluster).toBe(LAB2)
  })

  /**
   * The sentinel is this form's word for "no cluster" and must never reach the
   * wire. A Select cannot carry the empty string as an option value -- Radix
   * reads an empty value as "nothing is selected" -- so the translation exists,
   * and a translation that is forgotten sends the server a cluster id it has
   * never issued. The server would store it: cluster is a free string there,
   * validated for representability and not for existence.
   */
  it('sends an empty cluster, and never its own sentinel, when none was chosen', async () => {
    const fetchMock = stubFactory({ clusters: [clusterFixture(HOMELAB, 'homelab')] })
    const user = userEvent.setup()

    renderImages()
    await catalogLoaded()

    await user.type(screen.getByLabelText('Name'), 'workers')
    await user.click(screen.getByRole('button', { name: 'Create schematic' }))

    await waitFor(() => expect(bodiesPostedTo(fetchMock, '/api/v1/schematics')).toHaveLength(1))
    const [body] = bodiesPostedTo(fetchMock, '/api/v1/schematics') as [{ cluster: string }]
    expect(body.cluster).toBe('')
    // Said twice on purpose: the first assertion would also pass if the field
    // were dropped from the body entirely, and the second names the thing that
    // must not appear.
    expect(JSON.stringify(body)).not.toContain('__unfiled__')
  })

  it('shows the cluster by name in the saved table, not by its id', async () => {
    stubFactory({
      clusters: [clusterFixture(HOMELAB, 'homelab')],
      saved: [schematicFixture({ cluster: HOMELAB, name: 'workers' })],
    })

    renderImages()

    const row = await screen.findByRole('button', { name: 'Schematic workers' })
    expect(within(row).getByText('homelab')).toBeInTheDocument()
    expect(row).not.toHaveTextContent(HOMELAB)
  })

  /**
   * Filed under a cluster this installation no longer holds. The id is shown
   * rather than nothing, because "filed under something that is gone" and
   * "filed under nothing" are different facts and only one of them wants
   * attention.
   */
  it('shows the id when the cluster it names is gone, rather than an empty cell', async () => {
    stubFactory({
      clusters: [],
      saved: [schematicFixture({ cluster: HOMELAB, name: 'workers' })],
    })

    renderImages()

    const row = await screen.findByRole('button', { name: 'Schematic workers' })
    expect(within(row).getByText(HOMELAB)).toBeInTheDocument()
  })

  it('shows a dash for a schematic filed under no cluster', async () => {
    stubFactory({
      clusters: [clusterFixture(HOMELAB, 'homelab')],
      saved: [schematicFixture({ cluster: '', name: 'workers' })],
    })

    renderImages()

    const row = await screen.findByRole('button', { name: 'Schematic workers' })
    expect(within(row).getByText('—')).toBeInTheDocument()
    expect(row).not.toHaveTextContent('homelab')
  })
})
