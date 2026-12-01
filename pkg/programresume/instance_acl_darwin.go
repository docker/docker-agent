//go:build darwin && cgo

package programresume

/*
#include <errno.h>
#include <sys/acl.h>

// check_darwin_fd_acl returns 0 when fd has no extended ACL or only
// ACL_EXTENDED_DENY entries (such as macOS's default home-directory
// "everyone deny delete" ACE), 1 when any entry could grant access,
// or -errno on inspection failure.
static int check_darwin_fd_acl(int fd) {
	errno = 0;
	acl_t acl = acl_get_fd_np(fd, ACL_TYPE_EXTENDED);
	if (acl == NULL) {
		if (errno == ENOENT) {
			return 0;
		}
		return errno != 0 ? -errno : -EIO;
	}
	acl_entry_t entry = NULL;
	int rc = acl_get_entry(acl, ACL_FIRST_ENTRY, &entry);
	while (rc == 0) {
		acl_tag_t tag = ACL_UNDEFINED_TAG;
		if (acl_get_tag_type(entry, &tag) != 0) {
			int saved = errno != 0 ? errno : EIO;
			acl_free(acl);
			return -saved;
		}
		if (tag != ACL_EXTENDED_DENY) {
			acl_free(acl);
			return 1;
		}
		rc = acl_get_entry(acl, ACL_NEXT_ENTRY, &entry);
	}
	acl_free(acl);
	if (rc != -1) {
		return -EIO;
	}
	return 0;
}
*/
import "C"

import (
	"golang.org/x/sys/unix"
)

const dirTraverseOpenFlags = unix.O_SEARCH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func verifyNoGrantingACL(fd int, _ bool) error {
	switch rc := int(C.check_darwin_fd_acl(C.int(fd))); {
	case rc == 0:
		return nil
	case rc > 0:
		return errACLGranting
	default:
		return errACLUnverifiable
	}
}
