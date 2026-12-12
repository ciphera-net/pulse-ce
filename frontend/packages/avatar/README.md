# @ciphera-net/facet-avatar

One generated avatar per person and per visitor: the same image for the same
seed in every Ciphera app (Pulse, Ciphera ID, Warden).

- **Style:** DiceBear's Open Peeps (CC0 1.0, so no attribution is owed),
  round, on a light background from Facet's calm palette. Expressions are
  limited to calm and positive ones, with no eye patch and no masks.
- **Rendered locally**, in the browser or on the server. No request leaves the
  page. DiceBear's hosted API would receive every seed, and is never used.
- **Small first load:** `<Avatar>` loads the renderer (DiceBear and the ~250 KB
  style definition, ~95 KB gzipped) as a separate chunk, once per page. Until it
  arrives, it shows a quiet placeholder of the same size.

## Seeds: the privacy rules

| Who | Seed | Helper |
|---|---|---|
| A person | their stored avatar seed if they generated one, else their **user ID** | `personAvatarSeed({ userId, avatarSeed })` |
| A visitor | their **visitor key**, the same one the pseudonym is drawn from; it rotates monthly, so the avatar does too | `visitorAvatarSeed(visitorKey)` |

🔴 **Never seed from an email or a name.** An avatar must not be a function of
personal data, and under zero-knowledge identity most screens don't even have
the email. If a surface has no user ID, show no avatar.

🔑 `avatarSeed ?? userId` is fixed from the first release. Someone who never
generates a new avatar keeps the one they have, so adding stored seeds later
changes nobody's avatar on its own.

## Usage

```tsx
import { Avatar, personAvatarSeed, visitorAvatarSeed } from '@ciphera-net/facet-avatar'

<Avatar seed={personAvatarSeed({ userId: member.user_id })} size={36} />
<Avatar seed={visitorAvatarSeed(visitor.visitor_key)} size={32} />
```

| Prop | Type | Default | Notes |
|---|---|---|---|
| `seed` | `string` | — | From one of the helpers above |
| `size` | `number` | `32` | Width and height in px |
| `className` | `string` | — | Styling is inline (round, sized), so no app Tailwind classes are needed |
| `alt` | `string` | `''` | Empty: the name beside the avatar already says who it is |

Facet's `UserMenu` takes an avatar in its `avatar` prop (Facet ≥ 0.25.0).

### Server side

```ts
import { avatarDataUri, avatarSvg } from '@ciphera-net/facet-avatar/render'
```

Synchronous and pure: for an email or a static page.

## Stability

DiceBear is pinned to exact versions (`@dicebear/core` 10.7.0,
`@dicebear/styles` 10.6.0). `src/render.test.ts` holds golden hashes of the
SVG for fixed seeds. Any change that would alter avatars fails it on purpose:
a DiceBear upgrade, a palette change or an option change. Changing everyone's
avatar must be a decision, not a side effect.
