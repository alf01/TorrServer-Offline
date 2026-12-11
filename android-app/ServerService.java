package local.torrserver.sd;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Context;
import android.content.Intent;
import android.os.IBinder;
import android.util.AtomicFile;
import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.net.HttpURLConnection;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import org.json.JSONException;
import org.json.JSONObject;

public final class ServerService extends Service {
    static final String VERSION = "MatriX.152-offline.local.7";
    static final int PORT = 8090;
    static final String URL = "http://127.0.0.1:" + PORT;
    static volatile boolean online;
    static volatile String status = "Сервер остановлен";
    private final ExecutorService worker = Executors.newSingleThreadExecutor();
    private volatile boolean stopping;
    private Process child;
    private boolean submitted;


    public IBinder onBind(Intent intent) {
        return null;
    }

    public int onStartCommand(Intent intent, int flags, int startId) {
        NotificationManager manager = getSystemService(NotificationManager.class);
        manager.createNotificationChannel(new NotificationChannel("server", "TorrServer", NotificationManager.IMPORTANCE_LOW));
        PendingIntent open = PendingIntent.getActivity(this, 0, new Intent(this, MainActivity.class),
            PendingIntent.FLAG_IMMUTABLE | PendingIntent.FLAG_UPDATE_CURRENT);
        startForeground(1, new Notification.Builder(this, "server")
            .setSmallIcon(android.R.drawable.stat_sys_download)
            .setContentTitle("TorrServer microSD").setContentText("Локальный сервер · 127.0.0.1:" + PORT)
            .setContentIntent(open).setOngoing(true).build());
        if (intent != null && !submitted) {
            submitted = true;
            String selected = intent.getStringExtra("card");
            boolean share = intent.getBooleanExtra("lan", false);
            worker.execute(() -> launch(selected, share));
        }
        return START_NOT_STICKY;
    }

    private StorageTarget selectedStorage(String selected) throws IOException {
        for (StorageTarget target : StorageTarget.find(this)) {
            if (target.root.getPath().equals(selected)) return target;
        }
        throw new IOException("Выбранный накопитель недоступен для записи");
    }

    private static File directory(File path) throws IOException {
        if (!path.isDirectory() && !path.mkdirs()) throw new IOException("Не удалось создать папку");
        return path;
    }

    private void launch(String selected, boolean share) {
        synchronized (this) {
            if (stopping || (child != null && child.isAlive())) return;
        }
        status = "Запускается…";
        try {
            StorageTarget storage = selectedStorage(selected);
            File offline = directory(storage.offlineDirectory());
            File probe = File.createTempFile(".write-test-", ".tmp", offline);
            try (FileOutputStream stream = new FileOutputStream(probe)) {
                stream.write(0);
            } finally {
                probe.delete();
            }
            File state = directory(new File(getFilesDir(), "server"));
            File torrents = directory(new File(state, "torrents"));
            prepareSettings(state, offline);
            File executable = new File(getApplicationInfo().nativeLibraryDir, "libtorrserver.so");
            if (!executable.canExecute()) throw new IOException("Бинарник для архитектуры приставки недоступен");
            HomeNetwork network = share ? HomeNetwork.find(this) : null;
            List<String> command = new ArrayList<>(Arrays.asList(executable.getPath(), "--path", state.getPath(),
                "--torrentsdir", torrents.getPath(), "--ip", "127.0.0.1", "--port", Integer.toString(PORT)));
            if (network != null) {
                command.add("--ip");
                command.add(network.ip);
            }
            ProcessBuilder builder = new ProcessBuilder(command)
                .directory(state).redirectErrorStream(true)
                .redirectOutput(new File(state, "server.log"));
            if (network != null) builder.environment().put("TS_ANDROID_LAN_CIDR", network.subnet);
            synchronized (this) {
                if (stopping) return;
                child = builder.start();
            }
            Process process = child;
            for (int attempt = 0; attempt < 30 && !stopping && process.isAlive(); attempt++) {
                if (responding()) {
                    online = true;
                    status = "Сервер работает\nНакопитель: " + storage.name
                        + "\n" + storage.spaceLabel() + "\nПапка: " + offline.getCanonicalPath()
                        + (network == null ? "" : "\nАдрес для ПК: http://" + network.ip + ":" + PORT);
                    process.waitFor();
                    if (stopping) return;
                    throw new IOException("Процесс TorrServer завершился");
                }
                Thread.sleep(400);
            }
            if (!stopping) throw new IOException("TorrServer не запустился на порту " + PORT + ". Если запущен другой TorrServer, останови его.");
        } catch (Exception error) {
            online = false;
            if (!stopping) {
                status = "Ошибка запуска. " + error.getMessage();
                stopSelf();
            }
        }
    }

    private static boolean responding() {
        HttpURLConnection conn = null;
        try {
            conn = (HttpURLConnection) new URL(URL + "/echo").openConnection();
            conn.setConnectTimeout(500);
            conn.setReadTimeout(500);
            byte[] data = new byte[96];
            try (java.io.InputStream stream = conn.getInputStream()) {
                int count = stream.read(data);
                return count > 0 && VERSION.equals(new String(data, 0, count, StandardCharsets.UTF_8).trim());
            }
        } catch (IOException ignored) {
            return false;
        } finally {
            if (conn != null) conn.disconnect();
        }
    }

    static String configuredOfflinePath(Context context) {
        AtomicFile file = new AtomicFile(new File(context.getFilesDir(), "server/settings.json"));
        try {
            JSONObject root = new JSONObject(new String(file.readFully(), StandardCharsets.UTF_8));
            JSONObject config = root.optJSONObject("BitTorr");
            return config == null ? "" : config.optString("OfflineSavePath", "");
        } catch (IOException | JSONException ignored) {
            return "";
        }
    }

    private static void prepareSettings(File state, File offline) throws Exception {
        File settings = new File(state, "settings.json");
        AtomicFile file = new AtomicFile(settings);
        boolean fresh = !settings.exists();
        JSONObject root = fresh ? new JSONObject() : new JSONObject(new String(file.readFully(), StandardCharsets.UTF_8));
        JSONObject config = root.optJSONObject("BitTorr");
        if (config == null) config = new JSONObject();
        config.put("OfflineSavePath", offline.getCanonicalPath());
        config.put("StoreSettingsInJson", true);
        if (fresh) {
            config.put("OfflineAutoDownload", true);
            config.put("CacheSize", 64 * 1024 * 1024);
            config.put("ReaderReadAHead", 95);
            config.put("PreloadCache", 50);
            config.put("ConnectionsLimit", 25);
            config.put("TorrentDisconnectTimeout", 30);
            config.put("DisableUPNP", true);
        }
        root.put("BitTorr", config);
        FileOutputStream out = file.startWrite();
        try {
            out.write(root.toString().getBytes(StandardCharsets.UTF_8));
            file.finishWrite(out);
        } catch (Exception error) {
            file.failWrite(out);
            throw error;
        }
    }

    public synchronized void onDestroy() {
        stopping = true;
        online = false;
        if (child != null) child.destroy();
        worker.shutdownNow();
        if (!status.startsWith("Ошибка")) status = "Сервер остановлен";
        super.onDestroy();
    }
}
