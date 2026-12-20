export function BrandMark({ size = 36 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 64 64" fill="none" aria-hidden="true" className="brand-mark">
      <rect width="64" height="64" rx="18" fill="currentColor" />
      <path d="M16 45V19h7.2L32 32.4 40.8 19H48v26h-7.2V31.2L32 44 23.2 31.2V45z" fill="#EAF8F1" />
      <circle cx="51" cy="14" r="5" fill="#D9F99D" />
    </svg>
  )
}
