package local.torrserver.sd;

import android.app.Activity;
import android.content.Intent;
import android.os.Bundle;
import android.os.Handler;
import android.view.View;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.RadioButton;
import android.widget.RadioGroup;
import android.widget.ScrollView;
import android.widget.Switch;
import android.widget.TextView;
import java.util.List;

public final class MainActivity extends Activity {
    private final Handler handler = new Handler();
    private RadioGroup storageOptions;
    private Button start;
    private Button openInterface;
    private Switch lan;
    private TextView storageNotice;
    private TextView status;
    private StorageTarget selected;

    private final Runnable refresh = new Runnable() {
        public void run() {
            status.setText(ServerService.status);
            updateControls();
            handler.postDelayed(this, 1000);
        }
    };

    protected void onCreate(Bundle state) {
        super.onCreate(state);
        LinearLayout layout = new LinearLayout(this);
        layout.setOrientation(LinearLayout.VERTICAL);
        layout.setPadding(44, 32, 44, 32);
        ScrollView scroll = new ScrollView(this);
        scroll.setFillViewport(true);
        scroll.addView(layout);
        setContentView(scroll);

        TextView title = new TextView(this);
        title.setText("TorrServer microSD");
        title.setTextSize(26);
        layout.addView(title);
        TextView address = new TextView(this);
        address.setText("Адрес для Lampa на этой приставке\n" + ServerService.URL);
        address.setTextSize(18);
        layout.addView(address);

        TextView storageTitle = new TextView(this);
        storageTitle.setText("Накопитель для новых загрузок");
        storageTitle.setTextSize(20);
        layout.addView(storageTitle);
        storageNotice = new TextView(this);
        layout.addView(storageNotice);
        storageOptions = new RadioGroup(this);
        storageOptions.setOrientation(RadioGroup.VERTICAL);
        layout.addView(storageOptions);
        Button rescan = new Button(this);
        rescan.setText("Обновить список накопителей");
        rescan.setOnClickListener(v -> scan());
        layout.addView(rescan);

        lan = new Switch(this);
        lan.setText("Доступ из домашней сети");
        lan.setChecked(getPreferences(MODE_PRIVATE).getBoolean("lan", false));
        lan.setOnCheckedChangeListener((button, checked) ->
            getPreferences(MODE_PRIVATE).edit().putBoolean("lan", checked).apply());
        layout.addView(lan);

        start = new Button(this);
        start.setText("Запустить сервер");
        start.setOnClickListener(v -> {
            if (selected == null) return;
            Intent intent = new Intent(this, ServerService.class);
            intent.putExtra("card", selected.root.getPath());
            intent.putExtra("lan", lan.isChecked());
            startForegroundService(intent);
        });
        layout.addView(start);
        openInterface = new Button(this);
        openInterface.setText("Список торрентов");
        openInterface.setOnClickListener(v -> startActivity(new Intent(this, TorrentInterfaceActivity.class)));
        layout.addView(openInterface);
        Button stop = new Button(this);
        stop.setText("Остановить сервер");
        stop.setOnClickListener(v -> stopService(new Intent(this, ServerService.class)));
        layout.addView(stop);
        status = new TextView(this);
        status.setTextSize(17);
        layout.addView(status);
    }

    protected void onResume() {
        super.onResume();
        scan();
        handler.post(refresh);
    }

    protected void onPause() {
        handler.removeCallbacks(refresh);
        super.onPause();
    }

    private void scan() {
        storageOptions.removeAllViews();
        List<StorageTarget> targets = StorageTarget.find(this);
        String saved = getPreferences(MODE_PRIVATE).getString("storage", "");
        selected = StorageTarget.select(targets, saved, ServerService.configuredOfflinePath(this));
        for (StorageTarget target : targets) {
            RadioButton radio = new RadioButton(this);
            radio.setId(View.generateViewId());
            radio.setText(target.label());
            radio.setTextSize(17);
            radio.setPadding(12, 8, 12, 8);
            radio.setOnClickListener(v -> {
                selected = target;
                getPreferences(MODE_PRIVATE).edit().putString("storage", target.root.getPath()).apply();
                updateControls();
            });
            storageOptions.addView(radio);
            if (target == selected) storageOptions.check(radio.getId());
        }
        storageNotice.setVisibility(targets.isEmpty() ? View.VISIBLE : View.GONE);
        storageNotice.setText("Подключи доступную для записи USB-флешку или microSD");
        updateControls();
    }

    private void updateControls() {
        boolean online = ServerService.online;
        openInterface.setEnabled(online);
        lan.setEnabled(!online);
        start.setEnabled(!online && selected != null);
        for (int i = 0; i < storageOptions.getChildCount(); i++) {
            storageOptions.getChildAt(i).setEnabled(!online);
        }
    }
}
