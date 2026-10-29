import { createFileRoute } from '@tanstack/react-router'
import { InvitePage } from '@/components/account-entry'

export const Route = createFileRoute('/invite')({ component: InvitePage })
