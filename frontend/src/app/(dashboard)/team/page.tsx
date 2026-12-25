"use client";

import { Empty, ErrorNote, Field, FormButton, Loaded, PageHeader, RoleSelect, Row, Section, Select, roles } from "@/components/shared";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useAction, useData, useSession } from "@/lib/session";
import type { Team, User } from "@/lib/types";
import { formatDate } from "@/lib/utils";

const RoleField = () => (
  <Field label="Role">
    <Select name="role" defaultValue="developer">
      {roles.map((role) => (
        <option key={role}>{role}</option>
      ))}
    </Select>
  </Field>
);

export default function TeamPage() {
  const { client, can, me } = useSession();
  const manage = can("team.manage");
  const users = useData<User[]>(can("project.read") ? "/users" : null);
  const teams = useData<Team[]>("/teams");
  const action = useAction();
  const change = (work: () => Promise<unknown>) =>
    action.run(work).then(() => {
      users.reload();
      teams.reload();
    });

  return (
    <>
      <PageHeader
        title="Team"
        description="A role on the platform counts for all projects. For a single project, give a role there or use a team."
      />
      <ErrorNote>{action.error}</ErrorNote>
      <Section
        title="Users"
        action={
          manage && (
            <FormButton
              label="Add user"
              title="Add a user"
              description="Nobody is notified. The user can sign in from now on."
              submitLabel="Add"
              submit={async (fields) => {
                await client.post("/users", fields);
                users.reload();
              }}
            >
              <Field label="Signs in with">
                <Select name="provider">
                  <option value="github">GitHub</option>
                  <option value="gitlab">GitLab</option>
                </Select>
              </Field>
              <Field label="Login name">
                <Input name="login" required autoComplete="off" />
              </Field>
              <RoleField />
            </FormButton>
          )
        }
      >
        {!can("project.read") && <Empty>You may only see the projects you belong to.</Empty>}
        {can("project.read") && (
          <Loaded from={users}>
            {(list) =>
              list.map((u) => {
                const fixed = !manage || u.id === "admin" || u.id === me?.user.id;
                return (
                  <Row key={u.id}>
                    <div className="min-w-0 flex-1">
                      <p className="truncate text-sm font-medium">{u.name}</p>
                      <p className="truncate text-xs text-muted-foreground">
                        {u.id}, last active {formatDate(u.last_active)}
                      </p>
                    </div>
                    {fixed ? (
                      <span className="text-sm text-muted-foreground">{u.role}</span>
                    ) : (
                      <>
                        <RoleSelect
                          label={`Role of ${u.id}`}
                          value={u.role}
                          onChange={(role) =>
                            void change(() => client.request("PATCH", `/users/${encodeURIComponent(u.id)}`, { role }))
                          }
                        />
                        <FormButton
                          variant="ghost"
                          danger
                          label="Remove"
                          title={`Remove ${u.id}?`}
                          description="The sessions and API keys of this user end at once."
                          submitLabel="Remove"
                          submit={async () => {
                            await client.request("DELETE", `/users/${encodeURIComponent(u.id)}`);
                            users.reload();
                          }}
                        />
                      </>
                    )}
                  </Row>
                );
              })
            }
          </Loaded>
        )}
      </Section>
      <Section
        title="Teams"
        action={
          manage && (
            <FormButton
              label="New team"
              title="New team"
              description="Set the team in the settings of a project: its members then have their role there."
              submitLabel="Create"
              submit={async (fields) => {
                await client.post("/teams", fields);
                teams.reload();
              }}
            >
              <Field label="Name">
                <Input name="name" required />
              </Field>
              <Field label="Description">
                <Input name="description" />
              </Field>
            </FormButton>
          )
        }
      >
        <Loaded from={teams}>
          {(list) =>
            list.length === 0 ? (
              <Empty>There is no team.</Empty>
            ) : (
              list.map((t) => {
                const owner = manage || t.members.some((m) => m.user_id === me?.user.id && m.role === "owner");
                const members = `/teams/${t.id}/members`;
                const others = users.data?.filter((u) => !t.members.some((m) => m.user_id === u.id)) ?? [];
                return (
                  <div key={t.id} className="border-t border-border/50 px-6 py-4">
                    <div className="flex items-center justify-between gap-3">
                      <div className="min-w-0">
                        <p className="text-sm font-medium">{t.name}</p>
                        <p className="text-xs text-muted-foreground">{t.description}</p>
                      </div>
                      {owner && others.length > 0 && (
                        <FormButton
                          variant="outline"
                          label="Add member"
                          title={`Add a member to ${t.name}`}
                          submitLabel="Add"
                          submit={async (fields) => {
                            await client.post(members, fields);
                            teams.reload();
                          }}
                        >
                          <Field label="User">
                            <Select name="user_id">
                              {others.map((u) => (
                                <option key={u.id}>{u.id}</option>
                              ))}
                            </Select>
                          </Field>
                          <RoleField />
                        </FormButton>
                      )}
                    </div>
                    <ul className="mt-3 space-y-2">
                      {t.members.map((m) => (
                        <li key={m.id} className="flex flex-wrap items-center justify-between gap-2 text-sm">
                          <span className="min-w-0 flex-1 break-all">{m.user_id}</span>
                          {owner ? (
                            <>
                              <RoleSelect
                                label={`Role of ${m.user_id} in ${t.name}`}
                                value={m.role}
                                onChange={(role) =>
                                  void change(() => client.request("PATCH", `${members}/${m.id}`, { role }))
                                }
                              />
                              <Button
                                variant="ghost"
                                size="sm"
                                onClick={() => void change(() => client.request("DELETE", `${members}/${m.id}`))}
                              >
                                Remove
                              </Button>
                            </>
                          ) : (
                            <span className="text-muted-foreground">{m.role}</span>
                          )}
                        </li>
                      ))}
                    </ul>
                  </div>
                );
              })
            )
          }
        </Loaded>
      </Section>
    </>
  );
}
