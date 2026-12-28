import { createContext } from 'react'
import type { BootstrapData } from '@/types/flow'

export const PulseDirectory = createContext<Pick<BootstrapData, 'users' | 'projects' | 'initiatives' | 'teams'>>({
  users: [], projects: [], initiatives: [], teams: [],
})
