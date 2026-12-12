# @ciphera-net/facet-hold

Hold-to-confirm for destructive actions, the same in every Ciphera app:

- **`HoldDialog`**: the confirm dialog. The consequence, any input the action
  needs, then `[Cancel] [Hold to …]` as two equal columns.
- **`HoldToConfirm`**: the button inside it. Press and hold for 1.6 s; letting
  go early, or drifting off the button, does nothing.
- **`UndoProvider`** + **`useUndo`**: one Undo bar for the whole app. A
  confirmed action is **not sent** until the bar's 6 s window runs out; Undo
  cancels it.

A separate package (the `facet-avatar` precedent): apps that have no
destructive actions never install it, and an app on an older Facet minor is not
forced to upgrade.

## Setup

**1. Let Tailwind see the package.** Its components use Tailwind classes, and an
app's `@ciphera-net/facet/dist` glob does NOT match `facet-hold`. Without this
line the button and the bar render unstyled:

```ts
// tailwind.config.ts → content
'./node_modules/@ciphera-net/facet-hold/dist/**/*.{js,mjs,cjs}',
```

**2. The `destructive-foreground` colour must exist.** The fill draws
`bg-destructive` under a `text-destructive-foreground` label. Facet's preset
defines both. An app that overrides `destructive` with a flat value
(`destructive: 'rgb(var(--destructive) / <alpha-value>)'`) drops the
`foreground` key, and the label under the fill vanishes into it. Override with
both keys instead:

```ts
destructive: {
  DEFAULT: 'rgb(var(--destructive) / <alpha-value>)',
  foreground: 'rgb(var(--destructive-foreground) / <alpha-value>)',
},
```

**3. Mount the provider once**, high enough to survive route changes (in the
root providers, inside anything the commits need, such as the API client's
auth). A delete that navigates away (a site, a team) keeps its Undo.

```tsx
import { UndoProvider } from '@ciphera-net/facet-hold'

<UndoProvider>{children}</UndoProvider>   // windowMs defaults to 6000
```

## Usage

```tsx
import { HoldDialog, useUndo } from '@ciphera-net/facet-hold'

function RemoveMember({ member, open, onOpenChange }) {
  const { defer } = useUndo()
  return (
    <HoldDialog
      open={open}
      onOpenChange={onOpenChange}
      title="Remove member?"
      description={`Remove ${member.name} from the team? They lose access to all of its sites and settings.`}
      holdLabel="Hold to remove"
      icon={<UserMinusIcon className="h-4 w-4" />}
      onConfirm={() => {
        hideMember(member.id)                       // 1. hide it now (optimistic)
        defer({
          message: `${member.name} removed`,        // 2. what the bar says
          commit: ({ keepalive }) => removeMember(member.id, { keepalive }),
          onUndo: () => showMember(member.id),      // 3. Undo: put it back, nothing sent
          onCommitted: () => refreshMembers(),
          onError: (err) => { showMember(member.id); toast.error(messageFor(err)) },
        })
      }}
    />
  )
}
```

### The `commit` contract

`commit({ keepalive })` is called **exactly once**: when the window runs out;
at once when another action is confirmed (only one waits at a time, and nothing
confirmed is dropped); when the page is hidden or left; or when the provider
unmounts.

🔴 **With `keepalive: true` the page may be gone a moment later.** The request
must START SYNCHRONOUSLY: `fetch(url, { keepalive: true, … })` before any
`await`. A token refresh or anything else awaited in front of the fetch means
the request may never leave, and an action the person confirmed silently never
happens. Pass `keepalive` through to `fetch`; keep the body under 64 KB (the
browser's keepalive limit).

Hiding the page counts as leaving: `visibilitychange` is the last event a
phone reliably delivers before it discards a tab. So switching tabs ends the
Undo window early. That is the price of never losing a confirmed action.

`onError` must put the item back and say what went wrong. Never swallow it.

### A step before the action: `onConfirm` returning a promise

Authentication is not confirmation and stays: a password, 2FA or TOTP step-up
runs **inside** `onConfirm`, before `defer`. Return its promise: the hold shows
"Checking…", Cancel is off, the dialog closes when it resolves and stays open
if it rejects. Set `error` before rejecting so the dialog says why.

```tsx
<HoldDialog
  …
  disabled={!password}
  error={passwordError}
  onConfirm={async () => {
    setPasswordError(null)
    let token
    try { token = await reauthenticate(password) }
    catch { setPasswordError('That password is not right.'); throw new Error('reauth') }
    defer({ message: 'Account deleted', commit: ({ keepalive }) => deleteAccount(token, { keepalive }), … })
  }}
/>
```

### `HoldDialog`

| Prop | Type | Default | Notes |
|---|---|---|---|
| `open` / `onOpenChange` | `boolean` / `(open) => void` | — | Controlled |
| `title` | `ReactNode` | — | A question: "Delete Pulse?". A node (an icon before the words) is drawn in the same heading and names the dialog the same way; build it from phrasing content (a `span`). Since 0.1.1, with `@ciphera-net/facet` 0.25.3 or later |
| `description` | `ReactNode` | — | The consequence; read out as the dialog's description |
| `children` | `ReactNode` | — | What goes with it, a picker, a password field |
| `holdLabel` | `string` | — | "Hold to delete", "Hold to remove", "Hold to transfer" |
| `icon` | `ReactNode` | — | Before the label. A bin only where something is deleted |
| `disabled` | `boolean` | `false` | Until the action is ready |
| `onConfirm` | `() => void \| Promise<void>` | — | See above |
| `error` | `ReactNode` | — | A failed pre-step, shown as an alert |
| `cancelLabel` / `busyLabel` | `string` | `"Cancel"` / `"Checking…"` | |

Focus returns to the button that opened the dialog, when that button still exists.

### `HoldToConfirm`

| Prop | Type | Default | Notes |
|---|---|---|---|
| `children` | `ReactNode` | — | The label, icon included. Say "Hold to …": it is the accessible name |
| `onConfirm` | `() => void` | — | The latest one is called, even if it changed mid-hold |
| `durationMs` | `number` | `1600` | |
| `disabled` | `boolean` | `false` | Disabling mid-hold voids the hold |

### `UndoProvider` / `useUndo`

| | | |
|---|---|---|
| `windowMs` | `number`, default `6000` | How long the bar stays before the request is sent |
| `undoLabel` | `string`, default `"Undo"` | |
| `useUndo().defer(action)` | | Shows the bar; sends any action already waiting first |
| `useUndo().flush()` | | Sends what is waiting now (before a sign-out, say) |

The window pauses while the pointer is on the bar (not on touch). Focus does
not pause it: when the confirm removed the focused row, the bar gives focus to
Undo, and a pause on focus would hold the action forever.

A long `message` wraps onto a second line, or more, instead of being cut, so
an id at its end stays visible (since 0.1.2). The bar keeps its width (420 px,
or the screen less 32 px) and grows upward; the check and Undo stay centred
vertically, and a word too long for a line breaks rather than pushing the bar
wider.

## Behaviour and accessibility

- **Keyboard**: holding Enter or Space holds, with the same sweep as the
  pointer. A single press does nothing.
- **Screen readers and voice control** activate with one synthetic click
  (`detail === 0`) and cannot hold, so that click confirms at once. The Undo
  window is their safety net, and the bar announces itself (`role="status"`).
- **Touch**: no text selection, no long-press menu, no iOS callout during a
  hold.
- **Reduced motion**: the fill fades in place instead of sweeping; the hold is
  just as long. The bar does not slide in.
- **Colour**: Facet's `destructive` token. A tint at rest, the solid fill under
  the pointer, the label inverted under it. The Undo bar's check is the app's
  own `primary` (since 0.1.2; it was a fixed green), so each app's check takes
  its own colour.
