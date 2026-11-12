import { useLang } from '.'
import { orgVariablesEn, orgVariablesZh } from './org-variables-text'

export function useOrgVariablesText() {
  return useLang() === 'zh' ? orgVariablesZh : orgVariablesEn
}
