declare module 'virtual:worker-language-types' {
  const files: Record<string, string>
  export default files
}

// Builds fetch the declarations as a separate asset; dev and tests inline them.
declare module 'virtual:worker-language-types-loader' {
  const load: () => Promise<Record<string, string>>
  export default load
}
