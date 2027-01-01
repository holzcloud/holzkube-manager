// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import {
  api,
  type Me,
  type ServiceAccountToken,
  USER_ROLE_SENTENCE,
  USER_ROLES,
  type User,
  type UserRoleName,
} from '@/api'
import { DataTable } from '@/components/DataTable'
import { Problem } from '@/components/Problem'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { SESSION_QUERY_KEY } from '@/hooks/useSession'
import { formatDate, formatDateTime } from '@/lib/format'

/**
 * Accounts and roles.
 *
 * The screen shows only to an admin, because the route does. What it spends
 * its words on is the one thing an interface can get wrong here that costs
 * somebody a shell on the host: a change that leaves nobody able to manage the
 * instance. The server refuses those, and this says why *before* the refusal
 * rather than after it — an error message arriving on a click is a worse
 * teacher than a disabled button with a reason on it.
 *
 * Every mutation here is destructive, so every one of them goes through the
 * existing sudo dialog. Nothing on this screen re-implements that.
 */
export function AccountsCard() {
  const queryClient = useQueryClient()
  const users = useQuery({ queryKey: ['users'], queryFn: () => api.users.list() })

  const refresh = () => queryClient.invalidateQueries({ queryKey: ['users'] })

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Accounts</CardTitle>
      </CardHeader>
      <CardContent className="space-y-4">
        <p className="max-w-prose text-sm text-muted-foreground">
          Three roles. A <strong>reader</strong> looks; an <strong>operator</strong> runs the fleet;
          an <strong>admin</strong> also manages accounts and can download the credentials that make
          this instance unnecessary.
        </p>

        {users.error ? <Problem error={users.error} /> : null}
        {users.data && <AccountTable users={users.data} onChanged={refresh} />}

        <NewAccountForm onCreated={refresh} />

        <hr className="border-border" />

        <div className="space-y-2">
          <h3 className="text-sm font-medium">Service accounts</h3>
          <p className="max-w-prose text-xs text-muted-foreground">
            An identity for a machine rather than a person. It has a role like any other account and
            appears in the audit log under its own name, and it signs in by presenting a token on
            every request instead of holding a session — so it is never asked to re-authenticate for
            a destructive action. There is no password to ask for, and a token is not something
            another site can make a browser send.
          </p>
          <NewServiceAccountForm onCreated={refresh} />
        </div>
      </CardContent>
    </Card>
  )
}

/** Where the page goes when an unlink ended the session it was made from. */
function toSignInAfterUnlink() {
  window.location.assign('/login?reason=unlinked')
}

export function AccountTable({
  users,
  onChanged,
  onOwnSessionEnded = toSignInAfterUnlink,
}: {
  users: User[]
  onChanged: () => void
  onOwnSessionEnded?: () => void
}) {
  // People only, as the server counts them: a service account that is an admin
  // is nobody who can sign in.
  const admins = users.filter((u) => u.role === 'admin' && u.kind !== 'service')
  // Only people count: this mirrors SinglePersonAccount in
  // internal/auth/identity.go, which first-use linking (bindFirstIdentity) uses.
  // A service account never signs in through the provider, so it never makes
  // the answer to "whose identity is this" ambiguous.
  const personCount = users.filter((u) => u.kind !== 'service').length

  return (
    <DataTable
      label="Accounts"
      rows={users}
      keyOf={(u) => u.id}
      empty="There are no accounts."
      columns={[
        {
          key: 'account',
          label: 'Account',
          role: 'identity',
          className: 'text-sm',
          render: (u) => (
            <>
              {u.username}
              {u.self && <span className="ml-2 text-muted-foreground text-xs">(you)</span>}
            </>
          ),
        },
        {
          key: 'role',
          label: 'Role',
          render: (u) => <RoleCell user={u} adminCount={admins.length} onChanged={onChanged} />,
        },
        {
          key: 'signin',
          label: 'Sign-in',
          className: 'text-muted-foreground text-sm',
          render: (u) => <SignInCell user={u} />,
        },
        {
          key: 'actions',
          label: 'Actions',
          role: 'actions',
          render: (u) => (
            <AccountActions
              user={u}
              adminCount={admins.length}
              personCount={personCount}
              onChanged={onChanged}
              onOwnSessionEnded={onOwnSessionEnded}
            />
          ),
        },
      ]}
    />
  )
}

/**
 * The two rules the server enforces, stated where the control is so the button
 * carries the reason instead of the click producing it.
 *
 * They are separate because the remedies are: another admin can demote this
 * one, and nobody can remove the last one.
 */
function roleReasonFor(user: User, adminCount: number): string | undefined {
  if (user.role === 'admin' && user.kind !== 'service' && adminCount === 1) {
    return 'This is the only admin. Promote another account first, or nobody can manage this instance.'
  }
  if (user.self && user.role === 'admin') {
    return 'An account cannot take away its own admin role. Another admin can.'
  }
  return undefined
}

function RoleCell({
  user,
  adminCount,
  onChanged,
}: {
  user: User
  adminCount: number
  onChanged: () => void
}) {
  const setRole = useMutation({
    mutationFn: (role: UserRoleName) => api.users.setRole(user.id, role),
    onSuccess: onChanged,
  })
  const reason = roleReasonFor(user, adminCount)

  return (
    <>
      <Select
        value={user.role}
        onValueChange={(value) => setRole.mutate(value as UserRoleName)}
        disabled={reason !== undefined || setRole.isPending}
      >
        <SelectTrigger
          className="h-8 w-32 max-md:h-11 max-md:w-full"
          aria-label={`Role of ${user.username}`}
          title={reason}
        >
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {USER_ROLES.map((role) => (
            <SelectItem key={role} value={role} title={USER_ROLE_SENTENCE[role]}>
              {role}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {reason && <p className="mt-1 max-w-prose text-muted-foreground text-xs">{reason}</p>}
      {setRole.error ? <Problem error={setRole.error} /> : null}
    </>
  )
}

function SignInCell({ user }: { user: User }) {
  if (user.kind !== 'service') {
    if (!user.linked_identity) {
      return <>password</>
    }
    return (
      <>
        {user.linked_provider === ''
          ? 'password and single sign-on'
          : `password and single sign-on via ${user.linked_provider}`}
      </>
    )
  }
  return (
    <span>
      token
      {user.linked_identity && (
        // Never used to sign in -- the server ignores it -- but an earlier
        // release could make one, and a binding nobody can see is one nobody
        // removes.
        <span className="block text-xs">
          {user.linked_provider === ''
            ? 'leftover single sign-on link (never used to sign in)'
            : `leftover single sign-on link to ${user.linked_provider} (never used to sign in)`}
        </span>
      )}
      <span className="block text-xs">
        {user.last_used_at === '' ? 'never used' : `last used ${formatDateTime(user.last_used_at)}`}
      </span>
      {user.token_issued_at !== '' && (
        <span className="block text-xs">issued {formatDate(user.token_issued_at)}</span>
      )}
    </span>
  )
}

function AccountActions({
  user,
  adminCount,
  personCount,
  onChanged,
  onOwnSessionEnded,
}: {
  user: User
  adminCount: number
  personCount: number
  onChanged: () => void
  onOwnSessionEnded: () => void
}) {
  const [resetting, setResetting] = useState(false)
  const [password, setPassword] = useState('')
  const [token, setToken] = useState<ServiceAccountToken | null>(null)

  const isService = user.kind === 'service'
  const linked = user.linked_identity
  const lastAdmin = user.role === 'admin' && !isService && adminCount === 1

  const rotate = useMutation({
    mutationFn: () => api.serviceAccounts.rotate(user.id, user.username),
    onSuccess: (result) => {
      setToken(result)
      onChanged()
    },
  })
  const reset = useMutation({
    mutationFn: () => api.users.resetPassword(user.id, password),
    onSuccess: () => {
      setResetting(false)
      setPassword('')
    },
  })
  const remove = useMutation({
    mutationFn: () => api.users.remove(user.id, user.username),
    onSuccess: onChanged,
  })

  return (
    <div className="flex flex-col gap-1 md:items-end">
      <div className="flex gap-2 max-md:flex-col">
        {isService ? (
          <Button
            type="button"
            size="sm"
            variant="outline"
            className="max-md:h-11"
            disabled={rotate.isPending}
            title="Mints a new token and stops the old one working. That is the only revocation there is — a token cannot be read back, because only its hash was kept."
            onClick={() => rotate.mutate()}
          >
            Rotate token
          </Button>
        ) : (
          <Button
            type="button"
            size="sm"
            variant="outline"
            className="max-md:h-11"
            onClick={() => setResetting((open) => !open)}
          >
            Reset password
          </Button>
        )}
        {linked && (
          <UnlinkSingleSignOn
            user={user}
            personCount={personCount}
            onChanged={onChanged}
            onOwnSessionEnded={onOwnSessionEnded}
          />
        )}
        <Button
          type="button"
          size="sm"
          variant="destructive"
          className="max-md:h-11"
          disabled={lastAdmin || remove.isPending}
          title={
            lastAdmin
              ? 'This is the only admin. Removing it leaves nobody able to manage this instance.'
              : undefined
          }
          onClick={() => remove.mutate()}
        >
          Remove
        </Button>
      </div>

      {resetting && (
        <div className="flex items-center gap-2 max-md:flex-col max-md:items-stretch">
          <Label htmlFor={`reset-${user.id}`} className="sr-only">
            New password for {user.username}
          </Label>
          <Input
            id={`reset-${user.id}`}
            type="password"
            value={password}
            className="h-8 w-64 max-md:h-11 max-md:w-full"
            placeholder="at least 12 characters"
            onChange={(event) => setPassword(event.target.value)}
          />
          <Button
            type="button"
            size="sm"
            className="max-md:h-11"
            disabled={password.length < 12 || reset.isPending}
            onClick={() => reset.mutate()}
          >
            Set
          </Button>
        </div>
      )}

      {token && <TokenOnce token={token} onDismiss={() => setToken(null)} />}

      {reset.error ? <Problem error={reset.error} /> : null}
      {rotate.error ? <Problem error={rotate.error} /> : null}
      {remove.error ? <Problem error={remove.error} /> : null}
    </div>
  )
}

/**
 * Removing an account's link to the identity provider, behind a confirmation.
 *
 * What the dialog spends its words on is what happens *after*: linking again is
 * a first-use act that only works from the local network address, and only
 * while there is exactly one account for a person; and the sessions that came
 * in through the link end with it -- the caller's own included, when it is one
 * of them. These are facts the click cannot be undone around, so they are said
 * before it rather than discovered.
 */
function UnlinkSingleSignOn({
  user,
  personCount,
  onChanged,
  onOwnSessionEnded,
}: {
  user: User
  personCount: number
  onChanged: () => void
  onOwnSessionEnded: () => void
}) {
  const [open, setOpen] = useState(false)
  // Read from the cache the shell fills, never fetched here -- the same
  // reading the sudo dialog does.
  const { data: me } = useQuery<Me>({
    queryKey: SESSION_QUERY_KEY,
    queryFn: api.me,
    enabled: false,
  })
  // A session that came in through single sign-on ends with the link it came
  // in through (the server ends it); a password session goes on.
  const endsThisSession = user.self && me?.sso === true
  const unlink = useMutation({
    mutationFn: () => api.users.unlinkIdentity(user.id, user.username),
    onSuccess: () => {
      setOpen(false)
      if (endsThisSession) {
        onOwnSessionEnded()
        return
      }
      onChanged()
    },
  })
  const provider = user.linked_provider === '' ? 'the identity provider' : user.linked_provider

  return (
    <>
      <Button
        type="button"
        size="sm"
        variant="outline"
        className="max-md:h-11"
        onClick={() => {
          // A refusal from the last attempt is about that attempt, not this one.
          unlink.reset()
          setOpen(true)
        }}
      >
        Unlink single sign-on
      </Button>

      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Unlink single sign-on for {user.username}?</DialogTitle>
            {user.kind === 'service' ? (
              <DialogDescription>
                {user.username} is a service account and never signs in through {provider}: the link
                is left over from an earlier release, and nothing uses it. Unlinking removes it. The
                token is not affected.
              </DialogDescription>
            ) : (
              <DialogDescription>
                {user.username} will no longer sign in through {provider}. The account, its password
                and its role stay. Linking it again happens from the local network address, because
                linking is refused on an address that only accepts single sign-on.
              </DialogDescription>
            )}
          </DialogHeader>
          {user.kind !== 'service' && personCount === 1 && (
            <p className="text-muted-foreground text-sm">
              Until it is linked again, the next single sign-on from the local network links this
              account — whoever completes it at the configured provider. Link it again right after
              this, and check here that it says the provider you expect.
            </p>
          )}
          {user.kind !== 'service' && personCount > 1 && (
            <p className="text-muted-foreground text-sm">
              This instance has {personCount} accounts for people (service accounts do not count).
              Single sign-on links on first use only while there is exactly one, so after this no
              account here can be linked again until it is the only one.
            </p>
          )}
          {user.kind !== 'service' &&
            (endsThisSession ? (
              <p className="text-muted-foreground text-sm">
                This is your account, and you signed in through single sign-on: this session ends
                with the link. Sign in again with the password on the local network — not through
                single sign-on, which would link whichever provider is configured at that moment.
              </p>
            ) : user.self ? (
              <p className="text-muted-foreground text-sm">
                This is your account. You signed in with the password, so you stay signed in.
              </p>
            ) : (
              <p className="text-muted-foreground text-sm">
                Any session {user.username} opened through single sign-on ends with the link.
                Sessions opened with the password go on.
              </p>
            ))}
          {unlink.error ? <Problem error={unlink.error} /> : null}
          <DialogFooter>
            <Button variant="outline" onClick={() => setOpen(false)}>
              Cancel
            </Button>
            <Button
              variant="destructive"
              disabled={unlink.isPending}
              onClick={() => unlink.mutate()}
            >
              {unlink.isPending ? 'Working…' : 'Unlink'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}

function NewAccountForm({ onCreated }: { onCreated: () => void }) {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [role, setRole] = useState<UserRoleName>('reader')

  const create = useMutation({
    mutationFn: () => api.users.create(username, password, role),
    onSuccess: () => {
      setUsername('')
      setPassword('')
      setRole('reader')
      onCreated()
    },
  })

  // Reader, and not operator, is the default that is chosen rather than the
  // one that is convenient. An account created by accident at the default
  // should be able to do the least.
  return (
    <form
      className="flex flex-wrap items-end gap-2"
      onSubmit={(event) => {
        event.preventDefault()
        create.mutate()
      }}
    >
      <div className="space-y-1.5">
        <Label htmlFor="new-username">New account</Label>
        <Input
          id="new-username"
          value={username}
          className="h-8 w-48"
          onChange={(event) => setUsername(event.target.value)}
        />
      </div>

      <div className="space-y-1.5">
        <Label htmlFor="new-password">Password</Label>
        <Input
          id="new-password"
          type="password"
          value={password}
          className="h-8 w-56"
          placeholder="at least 12 characters"
          onChange={(event) => setPassword(event.target.value)}
        />
      </div>

      <div className="space-y-1.5">
        <Label htmlFor="new-role">Role</Label>
        <Select value={role} onValueChange={(value) => setRole(value as UserRoleName)}>
          <SelectTrigger id="new-role" className="h-8 w-32">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {USER_ROLES.map((each) => (
              <SelectItem key={each} value={each} title={USER_ROLE_SENTENCE[each]}>
                {each}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>

      <Button
        type="submit"
        size="sm"
        disabled={username.length < 3 || password.length < 12 || create.isPending}
      >
        {create.isPending ? 'Creating…' : 'Create account'}
      </Button>

      {create.error ? <Problem error={create.error} /> : null}
    </form>
  )
}

/**
 * A token, shown the only time it exists.
 *
 * It is selectable text and not a copy button on purpose: the clipboard is
 * refused outside a secure origin, which is exactly where this product often
 * runs, and a token that silently failed to copy is a token somebody closes the
 * panel on. The dismiss is explicit for the same reason — nothing here should
 * disappear on a re-render.
 */
function TokenOnce({ token, onDismiss }: { token: ServiceAccountToken; onDismiss: () => void }) {
  return (
    <div
      role="alert"
      aria-label="New service account token"
      className="w-full space-y-2 rounded-md border border-amber-500/50 bg-amber-500/10 px-3 py-2"
    >
      <code className="block break-all font-mono text-xs">{token.token}</code>
      <p className="max-w-prose text-xs text-muted-foreground">{token.notice}</p>
      <Button type="button" size="sm" variant="outline" onClick={onDismiss}>
        I have copied it
      </Button>
    </div>
  )
}

function NewServiceAccountForm({ onCreated }: { onCreated: () => void }) {
  const [username, setUsername] = useState('')
  const [role, setRole] = useState<UserRoleName>('reader')
  const [token, setToken] = useState<ServiceAccountToken | null>(null)

  const create = useMutation({
    mutationFn: () => api.serviceAccounts.create(username, role),
    onSuccess: (result) => {
      setToken({ token: result.token, notice: result.notice })
      setUsername('')
      setRole('reader')
      onCreated()
    },
  })

  return (
    <div className="space-y-2">
      <form
        className="flex flex-wrap items-end gap-2"
        onSubmit={(event) => {
          event.preventDefault()
          create.mutate()
        }}
      >
        <div className="space-y-1.5">
          <Label htmlFor="new-service-username">New service account</Label>
          <Input
            id="new-service-username"
            value={username}
            className="h-8 w-48"
            onChange={(event) => setUsername(event.target.value)}
          />
        </div>

        <div className="space-y-1.5">
          <Label htmlFor="new-service-role">Role</Label>
          <Select value={role} onValueChange={(value) => setRole(value as UserRoleName)}>
            <SelectTrigger id="new-service-role" className="h-8 w-32">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {USER_ROLES.map((each) => (
                <SelectItem key={each} value={each} title={USER_ROLE_SENTENCE[each]}>
                  {each}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>

        <Button type="submit" size="sm" disabled={username.length < 3 || create.isPending}>
          {create.isPending ? 'Creating…' : 'Create service account'}
        </Button>

        {create.error ? <Problem error={create.error} /> : null}
      </form>

      {token && <TokenOnce token={token} onDismiss={() => setToken(null)} />}
    </div>
  )
}
