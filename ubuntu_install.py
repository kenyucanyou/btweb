# 使用说明
# 使用这个脚本之前需要先创建文件夹/usr/local/btweb/
# 然后把可执行文件btweb放到/usr/local/btweb/之后，再执行这个脚本
# 
# 执行完成后，后续可以通过systemctl restart btweb 来重启btweb服务
#
#!/usr/bin/env python3
import subprocess
import os

BINARY_PATH = "/usr/local/btweb/btweb"
SERVICE_PATH = "/etc/systemd/system/btweb.service"

service_content = """[Unit]
Description=btweb torrent panel
After=network-online.target
Wants=network-online.target

[Service]
WorkingDirectory=/usr/local/btweb
ExecStart=/usr/local/btweb/btweb -config /usr/local/btweb/config.json
Restart=on-failure
RestartSec=3

[Install]
WantedBy=multi-user.target
"""

def run_cmd(cmd: list):
    print(f"> Running: {' '.join(cmd)}")
    result = subprocess.run(cmd, capture_output=True, text=True)
    if result.returncode != 0:
        print(f"stderr: {result.stderr}")
        raise RuntimeError(f"Command failed: {' '.join(cmd)}")
    print(f"stdout: {result.stdout}\n")

def main():
    if os.geteuid() != 0:
        raise SystemExit("❌ 必须使用 root/sudo 运行此脚本！")

    # 检查二进制文件是否存在
    if not os.path.isfile(BINARY_PATH):
        raise SystemExit(f"❌ 文件不存在：{BINARY_PATH}")
    print(f"✅ 找到程序文件：{BINARY_PATH}")

    # 添加执行权限
    run_cmd(["chmod", "+x", BINARY_PATH])
    print(f"✅ 已添加执行权限 {BINARY_PATH}")

    # 写入 service
    with open(SERVICE_PATH, "w", encoding="utf-8") as f:
        f.write(service_content)
    print(f"✅ 已写入 systemd 单元文件：{SERVICE_PATH}")

    run_cmd(["systemctl", "daemon-reload"])
    run_cmd(["systemctl", "enable", "--now", "btweb"])
    run_cmd(["systemctl", "status", "btweb"])

if __name__ == "__main__":
    main()
