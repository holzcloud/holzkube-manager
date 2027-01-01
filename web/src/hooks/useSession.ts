// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api, type Me, type SystemStatus } from '@/api'
import { ProblemError } from '@/lib/problem'

/**
 * The session and instance state the whole shell reads.
 *
 * Everything here is a reflection of server state. Nothing about being logged
 * in, and nothing about the sudo window, is decided in the browser; this hook only asks and renders the answer.
 */

export const SESSION_QUERY_KEY = ['auth', 'me'] as const
export const STATUS_QUERY_KEY = ['system', 'status'] as const

export function useSystemStatus() {
  return useQuery<SystemStatus>({
    queryKey: STATUS_QUERY_KEY,
    queryFn: api.status,
    // The chain verdict and setup_required are cheap and worth being current.
    refetchInterval: 60_000,
    retry: 1,
  })
}

export interface Session {
  me: Me | undefined
  /** True once we know there is no operator account yet. */
  setupRequired: boolean
  /** True while either the status or the identity request is still in flight. */
  loading: boolean
  /**
   * True while we hold a confirmed identity and the server has not said 401.
   * A refetch that fails for any other reason (network, 5xx) keeps the last
   * confirmed identity: only a real 401 ends the session.
   */
  authenticated: boolean
  /**
   * True when the server could not be asked at all (no identity held, and the
   * request failed for a reason other than 401). Not a logged-out state: the
   * shell shows it in place instead of redirecting to /login.
   */
  unreachable: boolean
  login: (username: string, password: string) => Promise<void>
  logout: () => Promise<void>
  loggingOut: boolean
}

export function useSession(): Session {
  const queryClient = useQueryClient()
  const status = useSystemStatus()
  const setupRequired = status.data?.setup_required === true

  const me = useQuery<Me>({
    queryKey: SESSION_QUERY_KEY,
    queryFn: api.me,
    // Asking who we are before we know an account exists produces a
    // guaranteed 401 and a pointless audit-visible request.
    enabled: status.isSuccess && !setupRequired,
    retry: false,
  })

  // Only a 401 answers "who am I" with "nobody". Every other failure leaves the
  // question open; an identity already held stays valid until the server says
  // otherwise.
  const sessionEnded = me.error instanceof ProblemError && me.error.status === 401
  const authenticated = me.data !== undefined && !sessionEnded
  const unreachable =
    !authenticated &&
    !sessionEnded &&
    ((me.isError && me.data === undefined) || (status.isError && status.data === undefined))

  const login = useMutation({
    mutationFn: (credentials: { username: string; password: string }) =>
      api.login(credentials.username, credentials.password),
    onSuccess: async () => {
      // The session id rotates on login, so everything read before it was read
      // by a session that no longer exists.
      await queryClient.invalidateQueries()
    },
  })

  const logout = useMutation({
    mutationFn: async () => {
      // A session established through the identity provider has to end there
      // too. Destroying only the local one leaves the provider signed in, so
      // the next sign-in round-trips and returns immediately -- which is
      // indistinguishable, to the operator, from the sign-out being ignored.
      //
      // The route destroys the local session itself and answers where the
      // provider's logout is; the browser goes there. It is a POST and not a
      // navigation to the route, because a route a navigation can reach is
      // one any page can make the browser reach.
      if (me.data?.sso === true) {
        window.location.assign(await api.oidcLogout())
        return
      }
      await api.logout()
    },
    // Everything cached was read with this session and must not be shown to
    // whoever signs in next on this screen. Invalidating keeps the data and
    // only marks it stale, so the cache is cleared.
    onSuccess: () => {
      queryClient.clear()
    },
    // A sign-out that failed may have left the session standing: ask again
    // rather than guess.
    onError: async () => {
      await queryClient.invalidateQueries()
    },
  })

  return {
    me: me.data,
    setupRequired,
    loading: status.isPending || (me.isPending && me.fetchStatus !== 'idle'),
    authenticated,
    unreachable,
    login: async (username: string, password: string) => {
      await login.mutateAsync({ username, password })
    },
    logout: async () => {
      await logout.mutateAsync()
    },
    loggingOut: logout.isPending,
  }
}
