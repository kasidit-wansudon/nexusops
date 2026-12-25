package api

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	monitorlog "github.com/kasidit-wansudon/nexusops/internal/monitor/log"
	pipelinelog "github.com/kasidit-wansudon/nexusops/internal/pipeline/log"
	"github.com/kasidit-wansudon/nexusops/internal/platform"
	"github.com/kasidit-wansudon/nexusops/internal/team/role"
)

func (a *server) accountRoutes(r *gin.RouterGroup) {
	r.GET("/me", func(c *gin.Context) {
		user, err := a.Me(actorOf(c))
		if err != nil {
			fail(c, err)
			return
		}
		permissions := []role.Permission{}
		for _, p := range role.AllPermissions {
			if a.Allowed(actorOf(c), "", p) {
				permissions = append(permissions, p)
			}
		}
		c.JSON(http.StatusOK, gin.H{"user": user, "permissions": permissions})
	})
	r.POST("/logout", func(c *gin.Context) {
		reply(c, 0, nil, a.Sessions.Delete(bearer(c.Request)))
	})

	r.GET("/users", a.needAll(role.ProjectRead), func(c *gin.Context) { c.JSON(http.StatusOK, a.Users()) })
	r.POST("/users", a.needAll(role.TeamManage), func(c *gin.Context) {
		req := struct{ Provider, Login, Role string }{Provider: "github", Role: "developer"}
		if read(c, &req) {
			user, err := a.AddUser(actorOf(c), req.Provider, req.Login, req.Role)
			reply(c, http.StatusCreated, user, err)
		}
	})
	r.PATCH("/users/:id", a.needAll(role.TeamManage), func(c *gin.Context) {
		var req struct{ Role string }
		if read(c, &req) {
			user, err := a.SetUserRole(actorOf(c), c.Param("id"), req.Role)
			reply(c, http.StatusOK, user, err)
		}
	})
	r.DELETE("/users/:id", a.needAll(role.TeamManage), func(c *gin.Context) {
		reply(c, 0, nil, a.RemoveUser(actorOf(c), c.Param("id")))
	})

	r.GET("/api-keys", func(c *gin.Context) { c.JSON(http.StatusOK, a.Keys(actorOf(c))) })
	r.POST("/api-keys", func(c *gin.Context) {
		var req struct {
			Name        string   `json:"name"`
			ProjectID   string   `json:"project_id"`
			Permissions []string `json:"permissions"`
		}
		if read(c, &req) {
			key, err := a.CreateKey(actorOf(c), req.Name, req.ProjectID, req.Permissions)
			reply(c, http.StatusCreated, key, err)
		}
	})
	r.DELETE("/api-keys/:id", func(c *gin.Context) { reply(c, 0, nil, a.RevokeKey(actorOf(c), c.Param("id"))) })

	r.GET("/teams", func(c *gin.Context) { c.JSON(http.StatusOK, a.Teams(actorOf(c))) })
	r.POST("/teams", a.needAll(role.TeamManage), func(c *gin.Context) {
		var req struct{ Name, Description string }
		if read(c, &req) {
			team, err := a.CreateTeam(actorOf(c), req.Name, req.Description)
			reply(c, http.StatusCreated, team, err)
		}
	})
	managesTeam := func(c *gin.Context) {
		if !a.ManagesTeam(actorOf(c), c.Param("team")) {
			fail(c, fmt.Errorf("%w: only owners of the team may do this", platform.ErrDenied))
		}
	}
	r.POST("/teams/:team/members", managesTeam, func(c *gin.Context) {
		req := struct {
			UserID string `json:"user_id"`
			Role   string `json:"role"`
		}{Role: "developer"}
		if read(c, &req) {
			m, err := a.AddTeamMember(actorOf(c), c.Param("team"), req.UserID, req.Role)
			reply(c, http.StatusCreated, m, err)
		}
	})
	r.PATCH("/teams/:team/members/:member", managesTeam, func(c *gin.Context) {
		var req struct{ Role string }
		if read(c, &req) {
			reply(c, 0, nil, a.SetTeamRole(c.Param("team"), c.Param("member"), req.Role))
		}
	})
	r.DELETE("/teams/:team/members/:member", managesTeam, func(c *gin.Context) {
		reply(c, 0, nil, a.RemoveTeamMember(c.Param("team"), c.Param("member")))
	})
}

func (a *server) projectRoutes(r *gin.RouterGroup) {
	r.GET("/projects", func(c *gin.Context) { c.JSON(http.StatusOK, a.Projects(actorOf(c))) })
	r.POST("/projects", a.needAll(role.ProjectWrite), func(c *gin.Context) {
		var req struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Repository  string `json:"repository"`
			Branch      string `json:"branch"`
			TeamID      string `json:"team_id"`
		}
		if read(c, &req) {
			p, err := a.CreateProject(actorOf(c), platform.Project{
				Name: req.Name, Description: req.Description, Repository: req.Repository, Branch: req.Branch, TeamID: req.TeamID,
			})
			reply(c, http.StatusCreated, p, err)
		}
	})

	p := r.Group("/projects/:project")
	p.GET("", a.need(role.ProjectRead), func(c *gin.Context) {
		project, err := a.Project(c.Param("project"))
		reply(c, http.StatusOK, project, err)
	})
	p.PATCH("", a.need(role.ProjectWrite), func(c *gin.Context) {
		var req platform.ProjectChange
		if read(c, &req) {
			project, err := a.UpdateProject(actorOf(c), c.Param("project"), req)
			reply(c, http.StatusOK, project, err)
		}
	})
	p.DELETE("", a.need(role.ProjectDelete), func(c *gin.Context) {
		reply(c, 0, nil, a.DeleteProject(c.Request.Context(), actorOf(c), c.Param("project")))
	})
	p.PUT("/members/:user", a.need(role.TeamManage), func(c *gin.Context) {
		var req struct{ Role string }
		if read(c, &req) {
			project, err := a.SetProjectRole(actorOf(c), c.Param("project"), c.Param("user"), req.Role)
			reply(c, http.StatusOK, project, err)
		}
	})
	p.DELETE("/members/:user", a.need(role.TeamManage), func(c *gin.Context) {
		project, err := a.SetProjectRole(actorOf(c), c.Param("project"), c.Param("user"), "")
		reply(c, http.StatusOK, project, err)
	})

	environment := func(c *gin.Context) string { return c.DefaultQuery("environment", "production") }
	// The list shows masked values and needs env.read; the values themselves
	// need env.write.
	p.GET("/env", a.need(role.EnvRead), func(c *gin.Context) {
		vars, err := a.Variables(c.Param("project"), environment(c))
		reply(c, http.StatusOK, vars, err)
	})
	p.PUT("/env", a.need(role.EnvWrite), func(c *gin.Context) {
		var req struct {
			Environment string            `json:"environment"`
			Variables   map[string]string `json:"variables"`
		}
		if read(c, &req) {
			if req.Environment == "" {
				req.Environment = "production"
			}
			reply(c, 0, nil, a.SetVariables(actorOf(c), c.Param("project"), req.Environment, req.Variables))
		}
	})
	p.GET("/env/:name", a.need(role.EnvWrite), func(c *gin.Context) {
		value, err := a.Variable(c.Param("project"), environment(c), c.Param("name"))
		reply(c, http.StatusOK, gin.H{"value": value}, err)
	})
	p.DELETE("/env/:name", a.need(role.EnvWrite), func(c *gin.Context) {
		reply(c, 0, nil, a.DeleteVariable(actorOf(c), c.Param("project"), environment(c), c.Param("name")))
	})
	p.GET("/env-export", a.need(role.EnvWrite), func(c *gin.Context) {
		vars, err := a.ExportVariables(c.Param("project"), environment(c))
		reply(c, http.StatusOK, vars, err)
	})
}

func (a *server) pipelineRoutes(r *gin.RouterGroup) {
	r.GET("/pipelines", func(c *gin.Context) {
		c.JSON(http.StatusOK, a.Runs(actorOf(c), c.Query("project"), number(c, "limit")))
	})
	r.POST("/projects/:project/pipelines", a.need(role.PipelineRun), func(c *gin.Context) {
		var req platform.RunRequest
		if !read(c, &req) {
			return
		}
		// Another pipeline file is a change of what is executed.
		if req.Config != "" && !a.check(c, c.Param("project"), role.PipelineConfigure) {
			return
		}
		run, err := a.TriggerRun(actorOf(c), c.Param("project"), req)
		reply(c, http.StatusAccepted, run, err)
	})

	// with finds the run and checks the permission for its project.
	with := func(p role.Permission, h func(c *gin.Context, run *platform.Run)) gin.HandlerFunc {
		return func(c *gin.Context) {
			run, err := a.Run(c.Param("id"))
			if err != nil {
				fail(c, err)
				return
			}
			if a.check(c, run.ProjectID, p) {
				h(c, run)
			}
		}
	}
	r.GET("/pipelines/:id", with(role.ProjectRead, func(c *gin.Context, run *platform.Run) { c.JSON(http.StatusOK, run) }))
	r.POST("/pipelines/:id/cancel", with(role.PipelineRun, func(c *gin.Context, run *platform.Run) {
		run, err := a.CancelRun(run.ID)
		reply(c, http.StatusAccepted, run, err)
	}))
	r.POST("/pipelines/:id/retry", with(role.PipelineRun, func(c *gin.Context, run *platform.Run) {
		run, err := a.RetryRun(actorOf(c), run.ID)
		reply(c, http.StatusAccepted, run, err)
	}))
	r.GET("/pipelines/:id/logs", with(role.ProjectRead, func(c *gin.Context, run *platform.Run) {
		c.JSON(http.StatusOK, a.RunLog(run.ID, c.Query("step")))
	}))
	r.GET("/pipelines/:id/logs/stream", with(role.ProjectRead, a.streamRun))
	r.GET("/pipelines/:id/artifacts", with(role.ProjectRead, func(c *gin.Context, run *platform.Run) {
		list, err := a.Artifacts(c.Request.Context(), run.ID)
		reply(c, http.StatusOK, list, err)
	}))
	r.GET("/pipelines/:id/artifacts/:artifact", with(role.ProjectRead, func(c *gin.Context, run *platform.Run) {
		rc, art, err := a.OpenArtifact(c.Request.Context(), run.ID, c.Param("artifact"))
		if err != nil {
			fail(c, err)
			return
		}
		defer rc.Close()
		name := strings.NewReplacer(`"`, "_", "\\", "_", "\n", "_", "\r", "_").Replace(filepath.Base(art.Path))
		c.Header("Content-Type", "application/octet-stream")
		c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
		c.Header("X-Checksum-Sha256", art.Checksum)
		_, _ = io.Copy(c.Writer, rc)
	}))
}

// streamRun sends the output of a run line by line and ends with an event "end"
// that carries the final state.
func (a *server) streamRun(c *gin.Context, run *platform.Run) {
	out := openStream(c)
	next := 0
	quiet := time.Now()
	for {
		// Ask for the state first: what is written afterwards is still sent in
		// the next round.
		current, err := a.Run(run.ID)
		if err != nil {
			return
		}
		var lines []*pipelinelog.LogEntry
		lines, next = a.RunLogFrom(run.ID, next)
		for _, line := range lines {
			if !out.write("", line) {
				return
			}
			quiet = time.Now()
		}
		c.Writer.Flush()
		if current.Ended() {
			out.send("end", gin.H{"status": current.Status})
			return
		}
		if time.Since(quiet) > 15*time.Second {
			if !out.ping() {
				return
			}
			quiet = time.Now()
		}
		select {
		case <-c.Request.Context().Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (a *server) deploymentRoutes(r *gin.RouterGroup) {
	r.GET("/deployments", func(c *gin.Context) {
		c.JSON(http.StatusOK, a.Deployments(actorOf(c), c.Query("project"), c.Query("environment"), number(c, "limit")))
	})
	r.GET("/deployments/:id", func(c *gin.Context) {
		d, err := a.Deployment(c.Param("id"))
		if err != nil {
			fail(c, err)
			return
		}
		if a.check(c, d.ProjectID, role.ProjectRead) {
			c.JSON(http.StatusOK, d)
		}
	})

	p := r.Group("/projects/:project")
	p.POST("/deploy", a.need(role.DeployCreate), func(c *gin.Context) {
		var req platform.DeployRequest
		if read(c, &req) {
			d, err := a.Deploy(actorOf(c), c.Param("project"), req)
			reply(c, http.StatusAccepted, d, err)
		}
	})
	p.POST("/rollback", a.need(role.DeployRollback), func(c *gin.Context) {
		var req struct {
			Environment string `json:"environment"`
			Version     int    `json:"version"`
		}
		if read(c, &req) {
			d, err := a.Rollback(actorOf(c), c.Param("project"), req.Environment, req.Version)
			reply(c, http.StatusAccepted, d, err)
		}
	})
	p.POST("/promote", a.need(role.DeployCreate), func(c *gin.Context) {
		var req struct{ From, To string }
		if read(c, &req) {
			d, err := a.Promote(actorOf(c), c.Param("project"), req.From, req.To)
			reply(c, http.StatusAccepted, d, err)
		}
	})
	p.GET("/status", a.need(role.ProjectRead), func(c *gin.Context) {
		latest, active, err := a.Status(c.Param("project"), c.DefaultQuery("environment", "production"))
		reply(c, http.StatusOK, gin.H{"latest": latest, "active": active}, err)
	})
	p.POST("/environments/:environment/scale", a.need(role.DeployCreate), func(c *gin.Context) {
		var req struct{ Replicas int }
		if read(c, &req) {
			d, err := a.Scale(c.Request.Context(), actorOf(c), c.Param("project"), c.Param("environment"), req.Replicas)
			reply(c, http.StatusOK, d, err)
		}
	})
	p.DELETE("/environments/:environment", a.need(role.DeployRollback), func(c *gin.Context) {
		reply(c, 0, nil, a.StopEnvironment(c.Request.Context(), actorOf(c), c.Param("project"), c.Param("environment")))
	})

	p.GET("/logs", a.need(role.ProjectRead), func(c *gin.Context) {
		q, err := logQuery(c, platform.LogService(c.Param("project"), c.DefaultQuery("environment", "production")))
		if err != nil {
			fail(c, err)
			return
		}
		lines, err := a.Logs.Query(q)
		if lines == nil {
			lines = []*monitorlog.LogEntry{}
		}
		reply(c, http.StatusOK, lines, err)
	})
	p.GET("/logs/stream", a.need(role.ProjectRead), func(c *gin.Context) {
		q, err := logQuery(c, platform.LogService(c.Param("project"), c.DefaultQuery("environment", "production")))
		if err != nil {
			fail(c, err)
			return
		}
		live, stop := a.Logs.Subscribe(q.Service)
		defer stop()
		out := openStream(c)
		ping := time.NewTicker(15 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-c.Request.Context().Done():
				return
			case line := <-live:
				if (q.Level == "" || line.Level == q.Level) && !out.send("", line) {
					return
				}
			case <-ping.C:
				if !out.ping() {
					return
				}
			}
		}
	})
}

func (a *server) monitoringRoutes(r *gin.RouterGroup) {
	r.GET("/activity", func(c *gin.Context) {
		c.JSON(http.StatusOK, a.Events(actorOf(c), c.Query("project"), number(c, "limit")))
	})
	r.GET("/components", a.needAll(role.ProjectRead), func(c *gin.Context) { c.JSON(http.StatusOK, a.Components()) })
	r.GET("/alerts", func(c *gin.Context) { c.JSON(http.StatusOK, a.Alerts(actorOf(c))) })
	r.POST("/alerts/:id/acknowledge", func(c *gin.Context) {
		reply(c, 0, nil, a.Acknowledge(actorOf(c), c.Param("id")))
	})
	r.GET("/notifications", a.needAll(role.ProjectRead), func(c *gin.Context) { c.JSON(http.StatusOK, a.Notifications()) })
	r.PUT("/notifications", a.needAll(role.SettingsManage), func(c *gin.Context) {
		var req platform.NotifySettings
		if read(c, &req) {
			n, err := a.SetNotifications(actorOf(c), req)
			reply(c, http.StatusOK, n, err)
		}
	})
	r.POST("/notifications/test", a.needAll(role.SettingsManage), func(c *gin.Context) {
		reply(c, 0, nil, a.TestNotification(c.Request.Context()))
	})
}
