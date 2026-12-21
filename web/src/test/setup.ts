// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import '@testing-library/jest-dom/vitest'
import { cleanup, configure } from '@testing-library/react'
import { afterEach, beforeEach, expect, vi } from 'vitest'

// A findBy or waitFor gives up after a second by default. That is a limit on
// how long a test may wait for something that is already coming, and a machine
// that is also running the Go suite, the linter and a browser (task ci:fast)
// takes longer than that to render a page -- which reads as a missing element.
// Waiting longer costs nothing when the element appears, and a test that
// really fails still fails, five seconds later.
configure({ asyncUtilTimeout: 5000 })

/**
 * `toMatchTextContent`: the partial / RegExp text match that vitest's browser
 * runner has since version 5, where `toHaveTextContent` became an exact match.
 * jest-dom's own `toHaveTextContent` is a partial match, so the same assertion
 * would mean two things in the two projects. Tests that want a partial or
 * RegExp match say `toMatchTextContent`, and this gives the jsdom project the
 * browser runner's meaning: whitespace is collapsed unless asked otherwise.
 */
expect.extend({
  toMatchTextContent(
    received: Node | null,
    expected: string | number | RegExp,
    options: { normalizeWhitespace: boolean } = { normalizeWhitespace: true },
  ) {
    const raw = received?.textContent ?? ''
    const actual = options.normalizeWhitespace ? raw.replace(/\s+/g, ' ').trim() : raw
    const pass =
      expected instanceof RegExp ? expected.test(actual) : actual.includes(String(expected))
    return {
      pass,
      message: () =>
        `Expected element ${pass ? 'not to' : 'to'} match text content ${String(expected)}\nReceived: ${actual}`,
    }
  },
})

/**
 * jsdom implements neither matchMedia nor the layout APIs Radix reaches for.
 * Both are stubbed here rather than in each test, so a test that forgets is a
 * test that still runs.
 *
 * The default answer for `prefers-color-scheme: dark` is `true`: the product is
 * dark-first, so the default in the test environment is the product's
 * default. Tests that care set their own stub via `stubMatchMedia`.
 */

export function stubMatchMedia(prefersDark: boolean): void {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      matches: query.includes('prefers-color-scheme: dark') ? prefersDark : false,
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  )
}

beforeEach(() => {
  localStorage.clear()
  document.documentElement.className = ''
  document.documentElement.style.colorScheme = ''
  stubMatchMedia(true)

  // Radix uses these for positioning and focus scopes. jsdom has neither.
  if (!('ResizeObserver' in globalThis)) {
    vi.stubGlobal(
      'ResizeObserver',
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    )
  }
  if (!Element.prototype.hasPointerCapture) {
    Element.prototype.hasPointerCapture = () => false
    Element.prototype.setPointerCapture = () => {}
    Element.prototype.releasePointerCapture = () => {}
  }
  if (!Element.prototype.scrollIntoView) {
    Element.prototype.scrollIntoView = () => {}
  }
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})
