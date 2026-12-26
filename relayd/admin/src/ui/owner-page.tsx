import type { ComponentChildren } from "preact";
import { useRole, useStore } from "../lib/store.ts";
import { Empty, LinkButton, Page } from "./kit.tsx";

/** The server refuses these requests to other roles as well. */
export function OwnerOnly({ title, children }: { title: string; children: ComponentChildren }) {
  const { isOwner } = useRole();
  const { session } = useStore();
  if (isOwner || !session) return <>{children}</>;
  return (
    <Page title={title}>
      <Empty title="Only an owner can open this page" action={<LinkButton to="/projects">All projects</LinkButton>}>
        Ask an owner of this server if you need a change here.
      </Empty>
    </Page>
  );
}
