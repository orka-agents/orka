package publisher

import (
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
)

type SCMFailure string

const (
	AuthenticationRefused SCMFailure = "AuthenticationRefused"
	PermissionDenied      SCMFailure = "PermissionDenied"
	RepositoryNotFound    SCMFailure = "RepositoryNotFound"
	ProtectedBranch       SCMFailure = "ProtectedBranch"
	NonFastForward        SCMFailure = "NonFastForward"
	RateLimited           SCMFailure = "RateLimited"
	Unreachable           SCMFailure = "Unreachable"
	UnknownSCMFailure     SCMFailure = "Unknown"
)

func (failure SCMFailure) Message() string {
	switch failure {
	case AuthenticationRefused:
		return "The remote refused authentication."
	case PermissionDenied:
		return "The remote denied permission for the operation."
	case RepositoryNotFound:
		return "The repository was not found or is not accessible with the supplied credentials."
	case ProtectedBranch:
		return "The remote rejected the push under a branch protection policy."
	case NonFastForward:
		return "The remote rejected the update because it was not a fast-forward or its lease was stale."
	case RateLimited:
		return "The remote rate limited the operation."
	case Unreachable:
		return "The remote could not be reached."
	case UnknownSCMFailure:
		return "The remote operation failed for an unclassified reason."
	default:
		return ""
	}
}

func (failure SCMFailure) Error() string { return failure.Message() }

func ClassifySCMResponse(status int, header http.Header, err error) SCMFailure {
	switch status {
	case http.StatusUnauthorized:
		return AuthenticationRefused
	case http.StatusForbidden:
		if header.Get("Retry-After") != "" || header.Get("X-RateLimit-Remaining") == "0" {
			return RateLimited
		}
		return PermissionDenied
	case http.StatusNotFound:
		return RepositoryNotFound
	case http.StatusTooManyRequests:
		return RateLimited
	case 0:
		if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
			return Unreachable
		}
	}
	return UnknownSCMFailure
}

var gitHTTPStatus = regexp.MustCompile(`^fatal: unable to access '.*': The requested URL returned error: (401|403|404|429)$`)

func IsRemoteGitCommand(command string) bool {
	return command == "ls-remote" || command == "fetch" || command == "push" || command == "clone"
}

func ClassifyGitFailure(command, stdout, stderr string) SCMFailure {
	if command == "push" {
		for line := range strings.SplitSeq(stdout, "\n") {
			fields := strings.SplitN(line, "\t", 3)
			if len(fields) != 3 || fields[0] != "!" {
				continue
			}
			switch fields[2] {
			case "[rejected] (non-fast-forward)", "[rejected] (stale info)":
				return NonFastForward
			case "[remote rejected] (protected branch hook declined)":
				return ProtectedBranch
			}
		}
	}
	for line := range strings.SplitSeq(stderr, "\n") {
		if match := gitHTTPStatus.FindStringSubmatch(line); match != nil {
			switch match[1] {
			case "401":
				return AuthenticationRefused
			case "403":
				return PermissionDenied
			case "404":
				return RepositoryNotFound
			case "429":
				return RateLimited
			}
		}
		if strings.HasPrefix(line, "fatal: Authentication failed for '") {
			return AuthenticationRefused
		}
		if strings.HasPrefix(line, "fatal: repository '") && strings.HasSuffix(line, "' not found") {
			return RepositoryNotFound
		}
		if command == "push" && strings.HasPrefix(line, "remote: error: GH006: Protected branch update failed for ") {
			return ProtectedBranch
		}
		if strings.HasPrefix(line, "fatal: unable to access '") &&
			(strings.Contains(line, "': Could not resolve host: ") || strings.Contains(line, "': Failed to connect to ")) {
			return Unreachable
		}
	}
	return UnknownSCMFailure
}
