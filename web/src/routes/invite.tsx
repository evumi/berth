import { createFileRoute } from '@tanstack/react-router'
import { InvitePage } from '@/components/account-entry'
import { AuthSkeleton } from '@/components/shell'

export const Route = createFileRoute('/invite')({ component: InvitePage, pendingComponent: AuthSkeleton })
