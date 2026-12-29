import { createFileRoute } from '@tanstack/react-router'
import { InvitePage } from '@/components/account-entry'
import { AuthSkeleton } from '@/components/auth-skeleton'

export const Route = createFileRoute('/invite')({ component: InvitePage, pendingComponent: AuthSkeleton })
