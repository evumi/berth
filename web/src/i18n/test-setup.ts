import { loadLang, SUPPORTED_LANGS } from './index'

await Promise.all(SUPPORTED_LANGS.map(loadLang))
