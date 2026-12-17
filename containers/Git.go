package containers

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/docker/docker/client"
	log "github.com/sirupsen/logrus"
	"github.com/thanhpk/randstr"
)

func (c *Container) GetCommit() (commit *string, err error) {
	if c.Branch == nil {
		return nil, nil
	}
	isRepo, err := c.isGitRepository()
	if err != nil {
		log.Error(err)
		return nil, err
	}
	if !isRepo {
		return nil, nil
	}
	err = c.Whitelist()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("git", "-C", c.Dir(), "rev-parse", "HEAD")

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Run(); err != nil {
		return nil, err
	}

	commitHash := strings.TrimSpace(out.String())
	return &commitHash, nil
}

func (c *Container) isGitRepository() (isRepo bool, err error) {
	dataPath := c.Dir()
	gitDir := path.Join(dataPath, ".git")
	info, err := os.Stat(gitDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return info.IsDir(), nil
}

func (c *Container) Whitelist() (err error) {
	dataPath := c.Dir()
	log.Info("whitelisting repo")
	err = exec.Command("git", "config", "--global", "--add", "safe.directory", dataPath).Run()
	if err != nil {
		log.Error("error while whitelisting repo")
		return err
	}
	log.Info("whitelisted repo")
	return nil
}

func (c *Container) Pull(cli *client.Client, token string, uri string, branch string, domain string) (err error) {
	log.Info("pulling repository")
	if c.ExpectingFirstCommit {
		log.Info("pulling first commit")
	} else {
		log.Info("pulling subsequent commit")
	}
	// check state is valid for pull
	shouldRestart := false
	status, err := c.getStatus(cli, nil, nil)
	if err != nil {
		return err
	}
	if status == "paused" {
		log.Error("unable tu pull while frozen")
		err = errors.New("unable to perform pull while the container is frozen")
		return err
	} else if status == "running" || status == "restarting" {
		log.Info("stopping container in preparation for pull - container will be restarted when finished")
		err = c.Stop(cli)
		if err != nil {
			return err
		}
		shouldRestart = true
	}
	gitUrl := "https://x-access-token:" + token + "@" + domain + "/" + uri
	isUpdated := false
	if c.ExpectingFirstCommit {
		shouldRestart = true
	}
	// check if git repo is initialized
	isRepo, err := c.isGitRepository()
	if err != nil {
		log.Error("error while checking if project is within a git repository: ", err)
		return err
	}
	// if the repo is not initialized, we will first pull aside the data, perform a clone, and move data back
	if !isRepo {
		log.Info("the container is not on a github repository, initializing")
		temporaryId, err := c.pullAside()
		if err != nil {
			return err
		}
		log.Info("initializing container")
		_, err = c.git("clone", "--depth", "1", "-b", branch, gitUrl, ".")
		if err != nil {
			log.Error("error while initializing: ", err)
			_ = c.bringTogether(temporaryId)
			return err
		}
		err = c.bringTogether(temporaryId)
		if err != nil {
			return err
		}
		isUpdated = true
	}
	// clean repo
	err = c.Whitelist()
	if err != nil {
		return err
	}
	if !isUpdated {
		// update remote url (token) before anything else touches the network
		log.Info("updating remote")
		_, err = c.git("remote", "set-url", "origin", gitUrl)
		if err != nil {
			log.Error("error while updating remote: ", err)
			return err
		}
	}
	log.Info("resetting repo")
	_, err = c.git("reset", "--hard")
	if err != nil {
		log.Error("error resetting repo: ", err)
		return err
	}
	log.Info("cleaning up repo")
	_, err = c.git("clean", "-dff")
	if err != nil {
		log.Error("error cleaning up repo: ", err)
		return err
	}
	if !isUpdated {
		// ensure correct branch
		log.Info("checking out branch")
		_, err = c.git("checkout", branch)
		if err != nil {
			log.Error("error while checking out branch: ", err)
			return err
		}
		// pull changes
		log.Info("pulling changes")
		_, err = c.git("pull", "--progress", "--rebase")
		if err != nil {
			log.Error("error while pulling changes: ", err)
			return err
		}
	}
	err = c.lfsPull()
	if err != nil {
		return err
	}
	// delete container to re-crease, just in case the .env file changed
	err = c.deleteContainer(cli)
	if err != nil {
		return err
	}
	err = c.createContainer(cli)
	if err != nil {
		return err
	}
	err = c.ReadyFs()
	if err != nil {
		return err
	}
	if shouldRestart {
		log.Info("restarting the container to match the initial state before pull")
		err = c.Start(cli)
		if err != nil {
			log.Error("error while restarting container: ", err)
			return err
		}
	}
	log.Info("finished pulling")
	return err
}

// git runs a git command inside the container data directory. LFS smudging is
// skipped so plain git operations never download LFS objects (which could fail
// with stale credentials); LFS content is fetched explicitly by lfsPull.
func (c *Container) git(args ...string) (string, error) {
	return c.runGit(true, args...)
}

func (c *Container) runGit(skipSmudge bool, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", c.Dir()}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if skipSmudge {
		cmd.Env = append(cmd.Env, "GIT_LFS_SKIP_SMUDGE=1")
	}
	out, err := cmd.CombinedOutput()
	output := strings.TrimSpace(string(out))
	if err != nil {
		return output, fmt.Errorf("git %s: %w: %s", args[0], err, output)
	}
	return output, nil
}

// lfsPull replaces LFS pointer files in the working tree with their content.
// It is a no-op for repositories that don't track any file with LFS.
func (c *Container) lfsPull() error {
	files, err := c.git("lfs", "ls-files", "-n")
	if err != nil {
		log.Error("error while listing lfs files: ", err)
		return err
	}
	if files == "" {
		return nil
	}
	log.Info("pulling lfs objects")
	// repairs repositories cloned before lfs was available (missing filters/hooks)
	_, err = c.git("lfs", "install", "--local", "--force")
	if err != nil {
		log.Error("error while installing lfs: ", err)
		return err
	}
	_, err = c.runGit(false, "lfs", "pull")
	if err != nil {
		log.Error("error while pulling lfs objects: ", err)
		return err
	}
	return nil
}

func (c *Container) getTemporaryFolder(temporaryId string) string {
	return filepath.Join(c.homeDir(), "tmp-"+temporaryId)
}

func (c *Container) pullAside() (temporaryId string, err error) {
	log.Info("pulling aside")
	temporaryId = randstr.Hex(8)
	targetPath := c.getTemporaryFolder(temporaryId)
	err = os.MkdirAll(targetPath, os.ModePerm)
	if err != nil {
		return "", err
	}
	originPath := c.Dir()
	r, err := exec.Command("rsync", "-a", "--remove-source-files", c.appendSlash(originPath), targetPath).Output()
	if err != nil {
		log.Error("error while pulling aside, trying to bring together: ", string(r), ", ", err)
		_ = c.bringTogether(temporaryId)
		return "", err
	}
	err = c.Clear()
	return temporaryId, err
}

func (c *Container) bringTogether(temporaryId string) (err error) {
	log.Info("bringing together aside")
	temporaryDirectory := c.getTemporaryFolder(temporaryId)
	originPath := c.Dir()
	r, err := exec.Command("rsync", "-a", "--remove-source-files", "--ignore-existing", c.appendSlash(temporaryDirectory), originPath).Output()
	if err != nil {
		log.Error("error while bringing together: ", string(r), ", ", err)
		return err
	}
	// cleanup
	err = os.RemoveAll(temporaryDirectory)
	if err != nil {
		log.Error("error while cleaning after bringing together")
	}
	return err
}

func (c *Container) appendSlash(str string) string {
	if len(str) == 0 || str[len(str)-1] != os.PathSeparator {
		return str + string(os.PathSeparator)
	}
	return str
}
