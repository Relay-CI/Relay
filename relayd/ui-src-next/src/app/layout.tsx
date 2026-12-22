import type { Metadata } from "next";
import "./globals.css";
import { ThemeProvider } from "@/components/theme-provider";

export const metadata: Metadata = {
  title: "Relay dashboard",
  description: "Relay deployment administration panel",
  icons: {
    icon: "/relay-app-icon.png",
    shortcut: "/relay-app-icon.png",
    apple: "/relay-app-icon.png",
  },
};

// Runs before first paint; ThemeProvider takes over after hydration.
const applySavedColorMode = `try{var m=localStorage.getItem("relay-color-mode");if(m==="system")m=matchMedia("(prefers-color-scheme: dark)").matches?"dark":"light";if(m==="light"||m==="dark"){var e=document.documentElement;e.dataset.colorMode=m;e.classList.toggle("dark",m==="dark");e.style.colorScheme=m}}catch(_){}`;

export default function RootLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  return (
    <html lang="en" data-color-mode="dark" className="dark" suppressHydrationWarning>
      <head>
        <script dangerouslySetInnerHTML={{ __html: applySavedColorMode }} />
      </head>
      <body className="antialiased">
        <ThemeProvider>
          {children}
        </ThemeProvider>
      </body>
    </html>
  );
}
