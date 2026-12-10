// SPDX-License-Identifier: GPL-2.0-only

#include <linux/fs.h>
#include <linux/init.h>
#include <linux/module.h>

#include "monofs.h"

struct file_system_type monofs_fs_type = {
	.owner		= THIS_MODULE,
	.name		= MONOFS_NAME,
	.init_fs_context = monofs_init_fs_context,
	.parameters	= monofs_fs_parameters,
	.kill_sb	= monofs_kill_sb,
	/*
	 * Do not set FS_USERNS_MOUNT: the filesystem opens a kernel TCP socket in
	 * the initial network namespace and carries a cluster-wide mount token.
	 * Allowing an unprivileged user namespace to trigger that connection would
	 * turn a local user into a network client with the mounter's privileges.
	 */
	.fs_flags	= 0,
};

static int __init monofs_init(void)
{
	int ret;

	ret = monofs_sysfs_init();
	if (ret)
		return ret;

	ret = register_filesystem(&monofs_fs_type);
	if (ret)
		monofs_sysfs_exit();

	return ret;
}

static void __exit monofs_exit(void)
{
	unregister_filesystem(&monofs_fs_type);
	monofs_sysfs_exit();
}

module_init(monofs_init);
module_exit(monofs_exit);

MODULE_AUTHOR("MonoFS contributors");
MODULE_DESCRIPTION("MonoFS read-only native kernel filesystem");
MODULE_LICENSE("GPL");
MODULE_ALIAS_FS(MONOFS_NAME);
MODULE_VERSION("0.2");
