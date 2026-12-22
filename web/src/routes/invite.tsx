import { createFileRoute } from '@tanstack/react-router'
import { InvitePage } from '@/components/account-entry'
import { AuthSkeleton } from '@/components/auth-layout'

export const Route = createFileRoute('/invite')({ component: InvitePage, pendingComponent: AuthSkeleton })
