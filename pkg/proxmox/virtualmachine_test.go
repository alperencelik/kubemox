package proxmox

import "testing"

func TestParseDiskConfiguration_SizeUnits(t *testing.T) {
	tests := []struct {
		size    string
		want    int
		wantErr bool
	}{
		{size: "32G", want: 32},
		{size: "2048M", want: 2},
		{size: "1T", want: 1024},
		{size: "2097152K", want: 2},
		{size: "2147483648", want: 2},
		{size: "1P", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.size, func(t *testing.T) {
			disks, err := parseDiskConfiguration(map[string]string{
				"scsi0": "local-lvm:vm-100-disk-0,size=" + tt.size,
			})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %+v", disks)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(disks) != 1 || disks[0].Size != tt.want {
				t.Fatalf("got %+v, want size %d", disks, tt.want)
			}
		})
	}
}
