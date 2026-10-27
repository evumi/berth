export const MAX_UPLOAD_SIZE = 256 * 1024 * 1024
export const MAX_UPLOAD_FILES = 1000
export const directoryPrefix = (prefix: string) => prefix && !prefix.endsWith('/') ? `${prefix}/` : prefix
export function validObjectKey(key: string): boolean {
  return key.length > 0 && new TextEncoder().encode(key).length <= 1024 && !/[\0\r\n]/.test(key)
}
export function folderKey(prefix: string, name: string): string | undefined {
  if (!name || name.startsWith('/') || name.endsWith('/') || name.includes('\\') || name.split('/').some((part) => !part || part === '.' || part === '..')) return
  const key = directoryPrefix(prefix) + name + '/'
  return validObjectKey(key) ? key : undefined
}
export function uploadKey(prefix: string, file: Pick<File, 'name' | 'webkitRelativePath'>, folder: boolean): string | undefined {
  const relative = folder ? file.webkitRelativePath : file.name
  if (!relative || relative.startsWith('/') || relative.includes('\\') || relative.split('/').some((part) => !part || part === '.' || part === '..')) return
  const key = directoryPrefix(prefix) + relative
  return validObjectKey(key) ? key : undefined
}
