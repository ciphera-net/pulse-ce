'use client'

import { toast as sonnerToast, type ExternalToast } from 'sonner'
import { CheckCircleIcon, AlertTriangleIcon, XIcon } from '../icons'
import { Spinner } from './Spinner'
import { cn } from '../utils/cn'
import { ReactNode } from 'react'

export interface ToastProps {
  t: string | number
  title: string | ReactNode | (() => ReactNode)
  description?: string | ReactNode | (() => ReactNode)
  type?: 'success' | 'error' | 'info' | 'warning' | 'loading'
}

// Success takes the app's own `primary` (every Facet consumer defines it), so
// each app's success check is its own colour, never a fixed green.
const stripeColors = {
  success: 'bg-primary',
  error: 'bg-red-500',
  warning: 'bg-amber-500',
  info: 'bg-blue-500',
  loading: 'bg-neutral-400',
}

const iconColors = {
  success: 'text-primary',
  error: 'text-red-500',
  warning: 'text-amber-500',
  info: 'text-blue-500',
  loading: 'text-neutral-500',
}

export function Toast({ t, title, description, type = 'info' }: ToastProps) {
  const renderedTitle =
    typeof title === 'function' ? (title as () => ReactNode)() : title
  const renderedDescription =
    typeof description === 'function'
      ? (description as () => ReactNode)()
      : description

  return (
    <div className="facet-glass w-full max-w-md border rounded-none flex overflow-hidden pointer-events-auto">
      {/* Accent stripe */}
      <div className={cn('w-1 shrink-0', stripeColors[type])} />

      <div className="flex items-start gap-3 p-4 flex-1 min-w-0">
        <div className={cn('mt-0.5 shrink-0', iconColors[type])}>
          {type === 'success' && <CheckCircleIcon className="w-5 h-5" />}
          {(type === 'error' || type === 'warning') && (
            <AlertTriangleIcon className="w-5 h-5" />
          )}
          {type === 'info' && <CheckCircleIcon className="w-5 h-5" />}
          {type === 'loading' && <Spinner size="sm" />}
        </div>

        <div className="flex-1 min-w-0">
          <div className="text-sm font-semibold text-foreground">
            {renderedTitle}
          </div>
          {renderedDescription && (
            <div className="mt-1 text-sm text-muted-foreground">
              {renderedDescription}
            </div>
          )}
        </div>

        <button
          onClick={() => sonnerToast.dismiss(t)}
          className="shrink-0 p-0.5 rounded-none text-neutral-400 hover:text-foreground transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          <XIcon className="w-4 h-4" />
        </button>
      </div>
    </div>
  )
}

const toastFn = (
  message: string | ReactNode | (() => ReactNode),
  options?: ExternalToast,
) => {
  return sonnerToast.custom(
    (t) => (
      <Toast t={t} title={message} description={options?.description} type="info" />
    ),
    options,
  )
}

export const toast = Object.assign(toastFn, {
  success: (
    message: string | ReactNode | (() => ReactNode),
    options?: ExternalToast,
  ) => {
    return sonnerToast.custom(
      (t) => (
        <Toast
          t={t}
          title={message}
          description={options?.description}
          type="success"
        />
      ),
      options,
    )
  },
  error: (
    message: string | ReactNode | (() => ReactNode),
    options?: ExternalToast,
  ) => {
    return sonnerToast.custom(
      (t) => (
        <Toast
          t={t}
          title={message}
          description={options?.description}
          type="error"
        />
      ),
      options,
    )
  },
  warning: (
    message: string | ReactNode | (() => ReactNode),
    options?: ExternalToast,
  ) => {
    return sonnerToast.custom(
      (t) => (
        <Toast
          t={t}
          title={message}
          description={options?.description}
          type="warning"
        />
      ),
      options,
    )
  },
  info: (
    message: string | ReactNode | (() => ReactNode),
    options?: ExternalToast,
  ) => {
    return sonnerToast.custom(
      (t) => (
        <Toast
          t={t}
          title={message}
          description={options?.description}
          type="info"
        />
      ),
      options,
    )
  },
  loading: (
    message: string | ReactNode | (() => ReactNode),
    options?: ExternalToast,
  ) => {
    return sonnerToast.custom(
      (t) => (
        <Toast
          t={t}
          title={message}
          description={options?.description}
          type="loading"
        />
      ),
      options,
    )
  },
  message: (
    message: string | ReactNode | (() => ReactNode),
    options?: ExternalToast,
  ) => {
    return sonnerToast.custom(
      (t) => (
        <Toast
          t={t}
          title={message}
          description={options?.description}
          type="info"
        />
      ),
      options,
    )
  },
  promise: <T,>(
    promise: Promise<T> | (() => Promise<T>),
    data?: {
      loading?: string | ReactNode
      success?: string | ReactNode | ((data: T) => ReactNode | string)
      error?: string | ReactNode | ((error: unknown) => ReactNode | string)
      description?:
        | string
        | ReactNode
        | ((data: unknown) => ReactNode | string)
      finally?: () => void | Promise<void>
    } & ExternalToast,
  ) => {
    const id = sonnerToast.custom(
      (t) => (
        <Toast
          t={t}
          title={data?.loading || 'Loading...'}
          description={data?.description as ReactNode}
          type="loading"
        />
      ),
      { ...data, duration: Infinity },
    )

    const p = typeof promise === 'function' ? promise() : promise

    p.then((result) => {
      const successMessage =
        typeof data?.success === 'function'
          ? data.success(result)
          : data?.success || 'Success'
      const description =
        typeof data?.description === 'function'
          ? data.description(result)
          : data?.description

      sonnerToast.custom(
        (t) => (
          <Toast
            t={t}
            title={successMessage}
            description={description as ReactNode}
            type="success"
          />
        ),
        { id, duration: 4000 },
      )
      return result
    }).catch((error: unknown) => {
      const errorMessage =
        typeof data?.error === 'function'
          ? data.error(error)
          : data?.error || 'Error'
      const description =
        typeof data?.description === 'function'
          ? data.description(error)
          : data?.description

      sonnerToast.custom(
        (t) => (
          <Toast
            t={t}
            title={errorMessage}
            description={description as ReactNode}
            type="error"
          />
        ),
        { id, duration: 4000 },
      )
      // The error toast has already surfaced the failure, and the caller
      // received `id` (not this chain) — re-throwing here would only produce
      // an unhandled rejection, so the chain ends quietly.
    }).finally(() => {
      if (data?.finally) data.finally()
    })

    return id
  },
  dismiss: sonnerToast.dismiss,
  custom: sonnerToast.custom,
})
