import { Link } from "../lib/router.tsx";

export function Mark({ size = 26 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 100 100" fill="none" aria-hidden>
      <path d="M32 24H65Q80 24 80 38Q80 54 65 58L52 62M52 62L72 86M32 24Q18 30 22 46Q26 60 52 62" stroke="currentColor" stroke-width="10" stroke-linecap="round" stroke-linejoin="round" />
    </svg>
  );
}

export function Brand({ to }: { to?: string }) {
  const content = (
    <>
      <Mark />
      Relay
    </>
  );
  return to ? (
    <Link to={to} class="brand">
      {content}
    </Link>
  ) : (
    <span class="brand">{content}</span>
  );
}
