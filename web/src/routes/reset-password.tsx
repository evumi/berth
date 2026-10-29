import { createFileRoute } from '@tanstack/react-router'
import { ResetPasswordPage } from '@/components/account-entry'

export const Route = createFileRoute('/reset-password')({ component: ResetPasswordPage })
