# AI Instructions

You are assisting Faulkner Reliability Engineering build a Static Site Manager to run on our Shared Web Hosts. It should enable us to easily add and remove root, subdomains, and more from the Caddyfile.

**Entry Point:** `main.go`

Always prefer:

- simplicity
- maintainability
- security
- readability

- Never use single character variables
- Never introduce unnecessary frameworks. Dependencies are fine when they make the code simpler: prefer a small, established library over hand-rolled code, and add it with `go get`. When unsure, ask instead of inventing behavior.
- Avoid global states.
- Favor composition over inheritance.
- Document public APIs.
- Write production-quality code.
- Use async only when it materially improves concurrency, responsiveness, or I/O scalability. Avoid unnecessary async complexity.

## Language Preference

- **Primary languages**: vanilla HTML5/CSS3/JavaScript
- **Backend language**: Go, standard library first, no cgo

### Naming Conventions

Standard Go naming, formatted with `gofmt`. No single character names, including receivers.

| Type | Convention | Example |
| --- | --- | --- |
| Exported names | `PascalCase` | `CaddyManager`, `LoadSettings()` |
| Internal names | `camelCase` | `findManagedBlocks()`, `siteRoot` |
| Constants | Same as above | `maxBodyBytes` |
| Files | `snake_case` | `system_info.go` |
| Log events and JSON fields | `snake_case` | `site_added`, `caddy_status` |

### Security Requirements

- Never hardcode secrets
- Use environment variables for configuration
- Validate all user input
- Escape or sanitize rendered content
- Never run commands through a shell; pass arguments to `os/exec`
- Log security-relevant events

### Logging

- Use structured logging where practical
- Never log secrets or credentials
- Include contextual identifiers in logs
- Prefer informative warnings/errors over generic messages

### Function Guidelines

- Use descriptive names that indicate purpose
- Prefer pure functions where possible
- **Maximum nesting depth**: 4 levels
- Use early returns, guard clauses, and extraction to reduce nesting
- Prefer flat over nested
- Handle errors and `nil` explicitly - don't let them propagate silently
- Declare variables **as close to first use** as possible
- Avoid package-level mutable state
- Use local variables over instance variables when possible
- All loops must have a **deterministic, verifiable upper bound** unless the loop is part of a long-running service worker
with explicit cancellation or timeout handling.
- Avoid bare `for {}` loops without clear, guaranteed exit conditions
- Use `for range` loops when possible
- **No recursion** in production code (direct or indirect)
- Avoid complex control flow that's hard to trace
- Use iteration instead of recursion; if recursion is unavoidable, add explicit depth limits

### Doc comments

- Required for exported functions, types and the package
- Start with the name and say what it does; mention errors and limits when they aren't obvious
