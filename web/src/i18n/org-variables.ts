import { pickLang, useLang } from '.'
import { orgVariablesEn, orgVariablesEs, orgVariablesJa, orgVariablesZh } from './org-variables-text'

export function useOrgVariablesText() {
  return pickLang(useLang(), { zh: orgVariablesZh, en: orgVariablesEn, ja: orgVariablesJa, es: orgVariablesEs })
}
