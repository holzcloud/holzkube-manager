// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import tailwindcss from '@tailwindcss/vite'
import { playwright } from '@vitest/browser-playwright'
import react from '@vitejs/plugin-react'
import { defaultExclude, defineConfig, type Plugin } from 'vitest/config'

/**
 * `emptyOutDir` wipes internal/httpapi/dist on every build, including the
 * tracked `.gitkeep` that lets `go build` succeed on a fresh clone before the
 * web bundle has ever been produced -- go:embed fails outright on a missing
 * directory. Re-emitting it as part of the bundle keeps that guarantee whether
 * the build was started through the Taskfile or with a bare `npm run build`.
 */
function keepEmbedDirectoryTracked(): Plugin {
  return {
    name: 'holzkube-manager:keep-embed-dir-tracked',
    generateBundle() {
      this.emitFile({ type: 'asset', fileName: '.gitkeep', source: '' })
    },
  }
}

/**
 * Where the list of bundled npm packages is written, inside the bundle directory.
 *
 * The Go generator (internal/thirdparty/cmd/notices) reads it, turns it into
 * THIRD_PARTY_NOTICES.txt beside it, and removes it again. It is the bundler and
 * not a walk over node_modules that says which packages are in the bundle,
 * because only the bundler knows: a dependency in package.json that nothing
 * imports (Geist, at the time this was written) ships nothing and owes nothing,
 * and a transitive one that is tree-shaken in ships code and owes its notice.
 */
export const BUNDLED_PACKAGES_FILE = 'third-party-web.json'

/**
 * The package directory a bundled module or asset comes from, relative to
 * web/, or null for the project's own sources.
 */
export function packageDir(id: string): string | null {
  const clean = id.replace(/^\0/, '').split('?', 1)[0] ?? ''
  const marker = 'node_modules/'
  const at = clean.lastIndexOf(marker)
  if (at < 0) {
    return null
  }
  const [first = '', second = ''] = clean.slice(at + marker.length).split('/')
  const name = first.startsWith('@') ? `${first}/${second}` : first
  return `${clean.slice(0, at + marker.length)}${name}`
}

/**
 * The package a bundler-generated virtual module belongs to, relative to web/.
 *
 * A virtual module (an id starting with NUL) is code the bundler writes into the
 * bundle itself, so no node_modules path names its origin. Rolldown's runtime
 * helpers are such code, and they are Rolldown's, under its MIT licence. Any
 * other virtual module stops the build: unnamed third-party code in the bundle
 * is exactly what the notices exist to prevent.
 */
export function virtualModuleDir(id: string): string | null {
  if (!id.startsWith('\0')) {
    return null
  }
  if (id.startsWith('\0rolldown/')) {
    return 'node_modules/rolldown'
  }
  throw new Error(
    `the bundle contains the virtual module ${JSON.stringify(id.slice(1))}, which no package names; ` +
      'find whose code it is and list it in virtualModuleDir, so its notice travels with the bundle',
  )
}

/**
 * Records every npm package that ends up in the bundle, code and assets alike.
 *
 * MIT, BSD, ISC and Apache-2.0 all ask that their notice travels with every
 * copy, and the minifier strips every licence comment from the bundle. So the
 * notices travel beside it instead, in THIRD_PARTY_NOTICES.txt, which this list
 * is the input for. Assets count: the fonts are files of their own, reach the
 * bundle through CSS, and are OFL-1.1, which has its own conditions.
 */
type BundledPackage = {
  dir: string
  name: string
  version: string
  declared: string
  // Every licence, copying and notice file the package ships, verbatim. The
  // texts travel in this file rather than being read again by the Go side, so
  // that the generator needs no node_modules and the Docker build, which has
  // none in its Go stage, can run it.
  files: { name: string; text: string }[]
}

function bundledPackages(): Plugin {
  return {
    name: 'holzkube-manager:bundled-packages',
    apply: 'build',
    async generateBundle(_options, bundle) {
      const webRoot = new URL('.', import.meta.url).pathname
      const dirs = new Set<string>()
      // The stylesheet's bare @imports are resolved by Tailwind, not by the
      // module graph, so they never appear among a chunk's modules. They are in
      // the bundle all the same: Tailwind's preflight, tw-animate-css and
      // shadcn's theme are CSS that lands in the shipped stylesheet. Read from
      // the source rather than listed here, so a new @import cannot be missed.
      const css = await readText(new URL('./src/index.css', import.meta.url).pathname)
      for (const match of css.matchAll(/@import\s+["']([^"'./][^"']*)["']/g)) {
        const spec = match[1] ?? ''
        const [first = '', second = ''] = spec.split('/')
        dirs.add(
          new URL(
            `./node_modules/${first.startsWith('@') ? `${first}/${second}` : first}`,
            import.meta.url,
          ).pathname,
        )
      }
      for (const output of Object.values(bundle)) {
        const ids = output.type === 'chunk' ? output.moduleIds : (output.originalFileNames ?? [])
        for (const id of ids) {
          const dir = packageDir(id) ?? virtualModuleDir(id)
          if (dir !== null) {
            // Assets name their origin relative to web/, modules absolutely.
            dirs.add(dir.startsWith('/') ? dir : `${webRoot}${dir}`)
          }
        }
      }
      const packages: BundledPackage[] = []
      for (const dir of [...dirs].sort()) {
        const manifest = JSON.parse(await readText(`${dir}/package.json`)) as {
          name?: string
          version?: string
          license?: unknown
        }
        const files: BundledPackage['files'] = []
        for (const name of (await listDir(dir)).sort()) {
          if (/^(licen[cs]e|copying|notice)/i.test(name)) {
            files.push({ name, text: await readText(`${dir}/${name}`) })
          }
        }
        packages.push({
          dir: dir.startsWith(webRoot) ? dir.slice(webRoot.length) : dir,
          name: manifest.name ?? '',
          version: manifest.version ?? '',
          declared: typeof manifest.license === 'string' ? manifest.license : '',
          files,
        })
      }
      this.emitFile({
        type: 'asset',
        fileName: BUNDLED_PACKAGES_FILE,
        source: `${JSON.stringify(packages, null, 2)}\n`,
      })
    },
  }
}

/**
 * The one Node API this config needs, reached without depending on Node's types.
 *
 * `@types/node` is deliberately absent and `tsconfig.json` curates `types`
 * explicitly: this package's sources are browser code, and pulling Node's
 * globals into the same program would make `process`, `Buffer` and `__dirname`
 * type-check inside `src/`, where none of them exist at runtime. Holding the
 * specifier in a variable keeps TypeScript from resolving a module it has no
 * types for, while Node resolves it perfectly well when the config runs.
 */
const NODE_FS = 'node:fs'

async function readText(path: string): Promise<string> {
  const fs = (await import(/* @vite-ignore */ NODE_FS)) as {
    readFileSync: (file: string, encoding: 'utf8') => string
  }
  return fs.readFileSync(path, 'utf8')
}

async function listDir(path: string): Promise<string[]> {
  const fs = (await import(/* @vite-ignore */ NODE_FS)) as {
    readdirSync: (dir: string) => string[]
  }
  return fs.readdirSync(path)
}

async function fileExists(path: string): Promise<boolean> {
  const fs = (await import(/* @vite-ignore */ NODE_FS)) as {
    existsSync: (candidate: string) => boolean
  }
  return fs.existsSync(path)
}

/**
 * Fails the browser project with the command that fixes it.
 *
 * The ordinary way a developer meets this suite is by not having the browser
 * yet, and what Playwright says on its own is `npx playwright install` -- which
 * is the wrong command here, because playwright is a devDependency of `web/` and
 * not of the repository root, so run from where the developer is standing it
 * installs a *different* copy at a version nothing pins.
 *
 * Declared on the browser project rather than at the root: each project gets its
 * own Vite server, so this never loads for the jsdom run.
 */
function requireBrowserBinary(): Plugin {
  return {
    name: 'holzkube-manager:require-browser-binary',
    async configResolved() {
      const { chromium } = await import('playwright')
      if (await fileExists(chromium.executablePath())) {
        return
      }
      throw new Error(
        'The browser test project needs a Chromium that is not installed yet.\n\n' +
          '    npm --prefix web exec -- playwright install chromium\n\n' +
          'That is the project\'s own runner, so the browser matches the pinned ' +
          'playwright version. It downloads roughly 150MB once and caches it. ' +
          'CI runs the same command. To skip this suite for one run: ' +
          'npm --prefix web run test -- --project jsdom',
      )
    },
  }
}

export default defineConfig({
  plugins: [react(), tailwindcss(), keepEmbedDirectoryTracked(), bundledPackages()],
  resolve: {
    alias: {
      // The single path alias. It is declared here and in tsconfig.json only;
      // components.json points shadcn at the same one, so a copied component
      // resolves identically in the bundler, in tsc and in vitest.
      '@': new URL('./src', import.meta.url).pathname,
    },
  },
  build: {
    // The bundle is compiled into the binary from here. go:embed reads the
    // directory at compile time, which is why the build order web-before-go is
    // a hard dependency rather than a convention.
    outDir: '../internal/httpapi/dist',
    emptyOutDir: true,

    // No module-preload polyfill. It is Vite's own code, injected as a virtual
    // module that no package directory owns, so the bundled-packages list could
    // not name it; and every browser this interface supports preloads modules
    // natively. Without it the bundle holds no third-party code that is missing
    // from THIRD_PARTY_NOTICES.txt.
    modulePreload: { polyfill: false },

    // Nothing is inlined as a data: URI, and this is a Content-Security-Policy
    // setting wearing a bundler's clothes.
    //
    // The server serves `font-src 'self'`, which does not permit `data:`. The
    // default inline limit is 4 KiB and rollup was putting the two smallest
    // font subsets — the Cyrillic-ext faces of both families — under it, so the
    // browser refused to load exactly those two and fell back for any text that
    // needed them. Nothing failed: the page renders, the glyphs are simply
    // somebody else's. It was found by loading the built UI in a browser and
    // reading the console, which is the only place it is visible at all.
    //
    // Zero rather than a larger CSP: the policy is the tight one and the build
    // is what should bend. The cost is one request for a subset almost nobody
    // loads, and `assets_test.go` fails the build if an inlined asset comes
    // back.
    assetsInlineLimit: 0,
  },
  server: {
    proxy: {
      // In dev the UI runs on Vite and the API on holzkube-managerd. secure:false
      // accepts the self-signed certificate generated on first run.
      '/api': {
        target: 'https://127.0.0.1:8443',
        changeOrigin: true,
        secure: false,
      },
    },
  },
  test: {
    // vitest lives in the build config on purpose: a second config file would
    // duplicate the path alias above, and the two would drift apart silently.
    // Two projects for the same reason: they are declared here so that both
    // inherit `resolve.alias` and `plugins` from the one config above, and the
    // Tailwind plugin in particular has to apply in BOTH -- the browser project
    // measures classes that plugin generates, and a project that did not run it
    // would measure an unstyled element and pass.
    //
    // `--project` selects one: `vitest run --project browser`. The bare command
    // runs both, which is what `task test:web` and CI's `Test web` step already
    // call, so neither of them had to learn a new command.
    projects: [
      {
        extends: true,
        test: {
          // Every setting this project has is the one the single `test` block
          // carried before the split; nothing about the jsdom suite changed.
          name: 'jsdom',
          environment: 'jsdom',
          globals: true,
          setupFiles: ['./src/test/setup.ts'],
          // vitest's 5 s per test is a limit for a hang, and a few of these
          // tests render whole routes: beside the Go suite and the linter on one
          // machine they have been measured at 5.2 s with nothing wrong.
          testTimeout: 20000,
          css: false,
          // The default include pattern matches `*.browser.test.tsx` too, so the
          // browser suite has to be excluded by name or it would run here as
          // well -- in an environment that lays nothing out, where every
          // measurement is zero and the sweep would pass vacuously. That failure
          // is silent, which is why the exclusion is explicit rather than a
          // narrower include.
          exclude: [...defaultExclude, '**/*.browser.test.?(c|m)[jt]s?(x)'],
        },
      },
      {
        extends: true,
        plugins: [requireBrowserBinary()],
        test: {
          name: 'browser',
          include: ['**/*.browser.test.?(c|m)[jt]s?(x)'],
          globals: true,
          // A layout measurement with the stylesheet switched off measures
          // nothing. This is the one setting that is deliberately the opposite
          // of the jsdom project's.
          css: true,
          // Limits for a hang, not for speed. The phone suites' beforeEach and
          // afterEach await page.viewport(), a round trip through the runner to
          // Chromium's setViewportSize with no deadline of its own, and a
          // headless renderer on a loaded machine can stay silent for tens of
          // seconds (web/scripts/layout-audit.mjs meets the same). The default
          // 30 s for a hook failed a release that way.
          hookTimeout: 120_000,
          testTimeout: 60_000,
          // `./src/test/setup.ts` is deliberately NOT inherited here. Everything
          // it does is a jsdom prosthesis -- matchMedia, ResizeObserver,
          // hasPointerCapture, scrollIntoView -- and a real browser has all four.
          // Stubbing them would replace the engine's behaviour with the fake this
          // project exists to stop relying on. The browser suite does its own
          // cleanup in an afterEach.
          browser: {
            enabled: true,
            // A factory, not the string `'playwright'`: vitest 4 split each
            // provider into its own package and takes the imported factory, so
            // the provider and the runner cannot be at two different versions.
            // `@vitest/browser-playwright` is pinned at 4.1.11 alongside
            // `@vitest/browser` and `vitest` for that reason.
            provider: playwright(),
            headless: true,
            // 1200x900 is the viewport a hand test measured the 384px dialog
            // at, so the width assertion runs against the same page the finding
            // came from. It is also comfortably above the 640px `sm` breakpoint, which
            // is the branch the dialog's width rule lives in.
            instances: [{ browser: 'chromium' }],
            viewport: { width: 1200, height: 900 },
          },
        },
      },
    ],
  },
})
