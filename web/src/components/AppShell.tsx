// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { Navigate, Outlet } from '@tanstack/react-router'
import { useState } from 'react'
import { CertificateBanner } from '@/components/CertificateBanner'
import { ChainBannerContainer } from '@/components/ChainBanner'
import { ConfigDriftBanner } from '@/components/ConfigDriftBanner'
import { DryRunBannerContainer } from '@/components/DryRunBanner'
import { Header } from '@/components/Header'
import { ResumeAfterProvider, SudoFailureNotice } from '@/components/ResumeAfterProvider'
import { BottomNav, NavDrawer, RailNav } from '@/components/Sidebar'
import { WhatsNewOnUpdate } from '@/components/WhatsNew'
import { useSession } from '@/hooks/useSession'

/**
 * The permanent shell. It wraps every authenticated route: the icon
 * rail (and, when opened, the drawer beside it), the header, the bottom tab
 * bar on a phone, and the content area every screen renders into.
 *
 * It is also the single gate in front of those routes:
 *   - while no operator account exists, everything goes to /setup;
 *   - without a live session, everything goes to /login.
 *
 * Neither of those is a security decision -- the server refuses regardless.
 * This only keeps the operator from staring at a screen full of 401s.
 */
export function AppShell() {
  const { setupRequired, authenticated, unreachable, loading } = useSession()
  // The drawer's state lives here because four things open it and three close
  // it: the rail's ellipsis, the header's menu button, the backdrop, and
  // following a link. Owned by one of them, the others would each need their
  // own rule.
  const [navOpen, setNavOpen] = useState(false)
  if (setupRequired) {
    return <Navigate to="/setup" replace />
  }
  if (loading) {
    return (
      <div className="flex h-dvh items-center justify-center text-sm text-muted-foreground">
        Loading…
      </div>
    )
  }
  if (unreachable) {
    // Not a logout: the server did not answer. Redirecting to /login here
    // would throw away the page the operator is on for a blip, and the login
    // screen would then fail to load as well.
    return (
      <div
        role="alert"
        className="flex h-dvh flex-col items-center justify-center gap-3 p-4 text-center text-sm"
      >
        <p className="font-medium">holzkube-manager cannot be reached.</p>
        <p className="max-w-prose text-muted-foreground">
          The server did not answer. You are not signed out; try again once it is back.
        </p>
        <button
          type="button"
          className="rounded-md border border-border px-3 py-1.5"
          onClick={() => window.location.reload()}
        >
          Try again
        </button>
      </div>
    )
  }
  if (!authenticated) {
    return <Navigate to="/login" replace search={{ reason: 'required' }} />
  }
  return (
    <div className="flex h-dvh flex-col">
      {/* Above the rail and the header, so a chain break is visible on
          every page regardless of where the operator navigated. */}
      <ChainBannerContainer />
      {/* Alongside it, for the same reason and at the same level: which mode
          the process is in is a fact about every screen, not about one.
         Both can apply at once and both are then shown. */}
      <DryRunBannerContainer />
      {/* And the third fact that is about every screen rather than one: a
          cluster whose client certificate is about to expire. When it does,
          every node in that cluster goes unreachable in the same second, and
          the operator who was not warned reads that as a dead cluster. */}
      <CertificateBanner className="px-4 pt-2" />
      {/* And a fifth, of the same kind: a node whose configuration has
          differed from its baseline for more than a day and was never
          confirmed. That is a statement about the cluster, not about the page
          it is read on, so it stands here. The 24 hours are the server's to
          count; this only shows what it reports, and cannot be dismissed. */}
      <ConfigDriftBanner className="px-4 pt-2" />
      {/* And a fourth: what the operator was doing before the identity
          provider took the page away. It belongs here rather than on the
          screen the action started on, because the provider hands the browser
          back to the dashboard and that is where they are standing. */}
      {/* The refusal comes first: it says why nothing happened, and the
          banner below only says what it was. Reading them the other way round
          would tell the operator to try again before telling them it cannot
          currently work. */}
      <SudoFailureNotice className="mx-4 mt-2" />
      <ResumeAfterProvider className="mx-4 mt-2" />
      <div className="flex min-h-0 flex-1">
        {/* The rail's ellipsis and the drawer's own contents both want the
            same state, and the drawer is one thing with two ways in. */}
        <RailNav moreOpen={navOpen} onOpenMore={() => setNavOpen((v) => !v)} />
        <NavDrawer open={navOpen} onNavigate={() => setNavOpen(false)} />
        {/* The backdrop, while the drawer is open. It is a button rather
            than a div so that closing the drawer is reachable without a
            pointer, and it carries a label because "" is what a screen reader
            would otherwise read out. */}
        {navOpen && (
          <button
            type="button"
            aria-label="Close the navigation"
            className="fixed inset-0 z-40 bg-background/70 lg:hidden"
            onClick={() => setNavOpen(false)}
          />
        )}
        <div className="flex min-w-0 flex-1 flex-col">
          <Header onOpenNav={() => setNavOpen(true)} />
          {/* 16px of padding on each side is 4% of a 390px phone. On a
              phone the bottom bar owns the last strip of the screen, so the
              content ends above it instead of under it. */}
          <main className="min-h-0 flex-1 overflow-auto p-3 pb-20 sm:p-4 sm:pb-20 md:p-6 md:pb-6">
            <Outlet />
          </main>
        </div>
      </div>
      {/* The phone's tab bar: below md only, fixed to the bottom edge. */}
      <BottomNav />
      {/* Opens by itself, once, the first time this browser meets a new
          version. Here because the navigation is rendered twice. */}
      <WhatsNewOnUpdate />
    </div>
  )
}
