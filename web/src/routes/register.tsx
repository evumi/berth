import { createFileRoute } from '@tanstack/react-router'
import { RegisterPage } from '@/components/account-entry'

export const Route = createFileRoute('/register')({ component: RegisterPage })
