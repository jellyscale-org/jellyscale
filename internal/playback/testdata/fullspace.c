// An LD_PRELOAD interposer for the checks of a worker's working space filling. It fails a tool's writes to
// regular files as a full disk fails them: the first cut short, the rest refused with ENOSPC. Pipes are left alone.
// $FULLSPACE_PLAN names a file that holds two numbers, "from to": the process's writes numbered from up to to
// (counted from 0) fail, and later ones succeed again, as when room comes back. With to at 0 they fail for
// good. A plan with an end is used by one process only: the first to reach it creates <plan>.done, and a
// process that starts after that writes as usual. Nothing else is changed.
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <unistd.h>

ssize_t write(int fd, const void *buf, size_t count) {
	static ssize_t (*real_write)(int, const void *, size_t);
	static long written, from = -1, to;
	static int mine;
	if (!real_write)
		real_write = dlsym(RTLD_NEXT, "write");
	const char *plan = getenv("FULLSPACE_PLAN");
	struct stat target;
	if (!plan || fstat(fd, &target) != 0 || !S_ISREG(target.st_mode))
		return real_write(fd, buf, count);
	if (from < 0) {
		FILE *numbers = fopen(plan, "r");
		if (!numbers || fscanf(numbers, "%ld %ld", &from, &to) != 2)
			from = 0, to = 0;
		if (numbers)
			fclose(numbers);
	}
	long number = written++;
	if (number < from || (mine && to > 0 && number >= to))
		return real_write(fd, buf, count);
	if (!mine) {
		char done[4096];
		snprintf(done, sizeof done, "%s.done", plan);
		if (access(done, F_OK) == 0)
			return real_write(fd, buf, count);
		mine = 1;
		if (to > 0)
			close(open(done, O_CREAT | O_WRONLY, 0600));
	}
	if (number == from && count > 1)
		return real_write(fd, buf, count / 2);
	errno = ENOSPC;
	return -1;
}
