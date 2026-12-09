package local.torrserver.sd;

import android.content.Context;
import android.os.Environment;
import android.os.storage.StorageManager;
import android.os.storage.StorageVolume;
import java.io.File;
import java.io.IOException;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Set;

final class StorageTarget {
    private static final double GIB = 1024.0 * 1024.0 * 1024.0;
    final File root;
    final String name;

    StorageTarget(File root, String name) {
        this.root = root;
        this.name = name;
    }

    File offlineDirectory() {
        return new File(root, "offline");
    }

    String spaceLabel() {
        return String.format(Locale.getDefault(), "Свободно %.1f из %.1f ГиБ",
            root.getUsableSpace() / GIB, root.getTotalSpace() / GIB);
    }

    String label() {
        return name + "\n" + spaceLabel() + "\n" + offlineDirectory().getPath();
    }

    static StorageTarget select(List<StorageTarget> targets, String preferred, String configuredOfflinePath) {
        StorageTarget configured = null;
        StorageTarget largest = null;
        long mostFree = -1;
        for (StorageTarget target : targets) {
            if (target.root.getPath().equals(preferred)) return target;
            if (configured == null && !configuredOfflinePath.isEmpty()
                    && target.matchesOfflinePath(configuredOfflinePath)) {
                configured = target;
            }
            long free = target.root.getUsableSpace();
            if (free > mostFree) {
                largest = target;
                mostFree = free;
            }
        }
        return configured != null ? configured : largest;
    }

    private boolean matchesOfflinePath(String path) {
        try {
            return offlineDirectory().getCanonicalPath().equals(path);
        } catch (IOException ignored) {
            return false;
        }
    }

    static List<StorageTarget> find(Context context) {
        List<StorageTarget> targets = new ArrayList<>();
        Set<String> seen = new HashSet<>();
        StorageManager manager = context.getSystemService(StorageManager.class);
        for (File root : context.getExternalFilesDirs(null)) {
            if (root == null || !Environment.MEDIA_MOUNTED.equals(Environment.getExternalStorageState(root))
                    || !Environment.isExternalStorageRemovable(root) || !root.isDirectory()
                    || !root.canWrite() || !seen.add(root.getPath())) {
                continue;
            }
            StorageVolume volume = manager == null ? null : manager.getStorageVolume(root);
            String name = volume == null ? "Съёмный накопитель" : volume.getDescription(context);
            if (volume != null && volume.getUuid() != null) name += " (" + volume.getUuid() + ")";
            targets.add(new StorageTarget(root, name));
        }
        return targets;
    }
}
