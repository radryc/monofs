// SPDX-License-Identifier: GPL-2.0-only

/*
 * Per-mount session surface under /sys/fs/monofs/.
 *
 * The kmod serves a read-only lower layer and never sees the overlay upper
 * directory, so it cannot enumerate changed files. What it can publish is:
 *
 *   overlay  - the overlay upper path associated with this mount (rw)
 *   reset    - start a new stats window (wo)
 *   stats    - mount identity and request telemetry (ro)
 *
 * monofs-session uses "overlay" to find the upper directory, then walks it
 * itself to build commits. "stats" is purely observational.
 */

#include <linux/atomic.h>
#include <linux/errno.h>
#include <linux/fs.h>
#include <linux/kernel.h>
#include <linux/kobject.h>
#include <linux/limits.h>
#include <linux/mutex.h>
#include <linux/slab.h>
#include <linux/string.h>
#include <linux/sysfs.h>
#include <linux/timekeeping.h>

#include "monofs.h"

static struct kset *monofs_kset;
static atomic_t monofs_sysfs_id = ATOMIC_INIT(0);

static ssize_t monofs_overlay_show(struct kobject *kobj,
				   struct kobj_attribute *attr, char *buf)
{
	struct monofs_fs_info *fsi = monofs_fsi_from_kobj(kobj);
	ssize_t ret;

	mutex_lock(&fsi->sysfs_lock);
	ret = sysfs_emit(buf, "%s\n", fsi->overlay_path ? fsi->overlay_path : "");
	mutex_unlock(&fsi->sysfs_lock);

	return ret;
}

static ssize_t monofs_overlay_store(struct kobject *kobj,
				    struct kobj_attribute *attr,
				    const char *buf, size_t count)
{
	struct monofs_fs_info *fsi = monofs_fsi_from_kobj(kobj);
	char *path;

	if (count == 0 || count >= PATH_MAX)
		return -EINVAL;

	path = kstrndup(buf, count, GFP_KERNEL);
	if (!path)
		return -ENOMEM;

	strim(path);
	if (path[0] && path[0] != '/') {
		kfree(path);
		return -EINVAL;
	}

	mutex_lock(&fsi->sysfs_lock);
	kfree(fsi->overlay_path);
	fsi->overlay_path = path[0] ? path : NULL;
	mutex_unlock(&fsi->sysfs_lock);

	if (!path[0])
		kfree(path);

	return count;
}

/*
 * Writing anything (for example "1") starts a new statistics window. It does
 * not touch the overlay: the kmod has no authority over local changes.
 */
static ssize_t monofs_reset_store(struct kobject *kobj,
				  struct kobj_attribute *attr,
				  const char *buf, size_t count)
{
	struct monofs_fs_info *fsi = monofs_fsi_from_kobj(kobj);

	atomic64_set(&fsi->stat_requests, 0);
	atomic64_set(&fsi->stat_ping, 0);
	atomic64_set(&fsi->stat_lookup, 0);
	atomic64_set(&fsi->stat_getattr, 0);
	atomic64_set(&fsi->stat_readdir, 0);
	atomic64_set(&fsi->stat_statfs, 0);
	atomic64_set(&fsi->stat_open, 0);
	atomic64_set(&fsi->stat_read, 0);
	atomic64_set(&fsi->stat_close, 0);
	atomic64_set(&fsi->stat_bytes_read, 0);

	WRITE_ONCE(fsi->native_reconnect_count, 0);
	WRITE_ONCE(fsi->native_io_error_count, 0);
	WRITE_ONCE(fsi->session_started_unix, ktime_get_real_seconds());
	WRITE_ONCE(fsi->session_generation,
		   READ_ONCE(fsi->session_generation) + 1);

	return count;
}

#define MONOFS_STATS_LINE(fmt, ...)					\
	do {								\
		len += sysfs_emit_at(buf, len, fmt, ##__VA_ARGS__);	\
	} while (0)

static ssize_t monofs_stats_show(struct kobject *kobj,
				 struct kobj_attribute *attr, char *buf)
{
	struct monofs_fs_info *fsi = monofs_fsi_from_kobj(kobj);
	u64 now = ktime_get_real_seconds();
	u64 started = READ_ONCE(fsi->session_started_unix);
	ssize_t len = 0;

	MONOFS_STATS_LINE("filesystem=%s\n", MONOFS_NAME);
	MONOFS_STATS_LINE("gateway=%s\n",
			  fsi->mount_opts.gateway ? fsi->mount_opts.gateway :
						    "<unset>");

	mutex_lock(&fsi->sysfs_lock);
	MONOFS_STATS_LINE("overlay=%s\n",
			  fsi->overlay_path ? fsi->overlay_path : "<unset>");
	mutex_unlock(&fsi->sysfs_lock);

	MONOFS_STATS_LINE("mounted_unix=%llu\n",
			  (unsigned long long)READ_ONCE(fsi->mounted_unix));
	MONOFS_STATS_LINE("session_generation=%llu\n",
			  (unsigned long long)READ_ONCE(fsi->session_generation));
	MONOFS_STATS_LINE("session_started_unix=%llu\n",
			  (unsigned long long)started);
	MONOFS_STATS_LINE("session_uptime_seconds=%llu\n",
			  (unsigned long long)(now > started ? now - started : 0));
	MONOFS_STATS_LINE("native_connected=%u\n",
			  monofs_native_connected(fsi) ? 1 : 0);
	MONOFS_STATS_LINE("native_session_id=%llu\n",
			  (unsigned long long)READ_ONCE(fsi->native_session_id));
	MONOFS_STATS_LINE("cluster_version=%llu\n",
			  (unsigned long long)READ_ONCE(fsi->cluster_version));
	MONOFS_STATS_LINE("namespace_generation=%llu\n",
			  (unsigned long long)READ_ONCE(fsi->native_namespace_generation));
	MONOFS_STATS_LINE("native_epoch=%llu\n",
			  (unsigned long long)READ_ONCE(fsi->native_epoch));
	MONOFS_STATS_LINE("reconnect_count=%llu\n",
			  (unsigned long long)READ_ONCE(fsi->native_reconnect_count));
	MONOFS_STATS_LINE("io_error_count=%llu\n",
			  (unsigned long long)READ_ONCE(fsi->native_io_error_count));
	MONOFS_STATS_LINE("request_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_requests));
	MONOFS_STATS_LINE("ping_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_ping));
	MONOFS_STATS_LINE("lookup_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_lookup));
	MONOFS_STATS_LINE("getattr_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_getattr));
	MONOFS_STATS_LINE("readdir_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_readdir));
	MONOFS_STATS_LINE("statfs_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_statfs));
	MONOFS_STATS_LINE("open_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_open));
	MONOFS_STATS_LINE("read_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_read));
	MONOFS_STATS_LINE("close_count=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_close));
	MONOFS_STATS_LINE("bytes_read=%llu\n",
			  (unsigned long long)atomic64_read(&fsi->stat_bytes_read));

	return len;
}

static struct kobj_attribute monofs_overlay_attr =
	__ATTR(overlay, 0644, monofs_overlay_show, monofs_overlay_store);
static struct kobj_attribute monofs_reset_attr =
	__ATTR(reset, 0200, NULL, monofs_reset_store);
static struct kobj_attribute monofs_stats_attr =
	__ATTR(stats, 0444, monofs_stats_show, NULL);

static struct attribute *monofs_sysfs_attrs[] = {
	&monofs_overlay_attr.attr,
	&monofs_reset_attr.attr,
	&monofs_stats_attr.attr,
	NULL,
};

static const struct attribute_group monofs_sysfs_group = {
	.attrs = monofs_sysfs_attrs,
};

static const struct attribute_group *monofs_sysfs_groups[] = {
	&monofs_sysfs_group,
	NULL,
};

static void monofs_sysfs_release(struct kobject *kobj)
{
	/* The owning monofs_fs_info frees itself in monofs_kill_sb(). */
}

static const struct kobj_type monofs_sysfs_ktype = {
	.release	= monofs_sysfs_release,
	.default_groups	= monofs_sysfs_groups,
};

int monofs_sysfs_init(void)
{
	monofs_kset = kset_create_and_add(MONOFS_NAME, NULL, fs_kobj);
	if (!monofs_kset)
		return -ENOMEM;

	return 0;
}

void monofs_sysfs_exit(void)
{
	if (!monofs_kset)
		return;

	kset_unregister(monofs_kset);
	monofs_kset = NULL;
}

int monofs_sysfs_register(struct monofs_fs_info *fsi)
{
	int ret;

	if (!fsi || fsi->sysfs_registered)
		return 0;
	if (!monofs_kset)
		return -ENODEV;

	fsi->sysfs_kobj.kset = monofs_kset;
	ret = kobject_init_and_add(&fsi->sysfs_kobj, &monofs_sysfs_ktype,
				   NULL, "monofs%u",
				   (unsigned int)atomic_inc_return(&monofs_sysfs_id) - 1);
	if (ret) {
		kobject_put(&fsi->sysfs_kobj);
		return ret;
	}

	fsi->sysfs_registered = true;
	return 0;
}

void monofs_sysfs_unregister(struct monofs_fs_info *fsi)
{
	if (!fsi || !fsi->sysfs_registered)
		return;

	fsi->sysfs_registered = false;
	kobject_del(&fsi->sysfs_kobj);
	kobject_put(&fsi->sysfs_kobj);
}
